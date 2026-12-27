package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Keep the production JSON and timeout handling. Only the HTTP transport is replaced.
func linkFixture(t *testing.T, handle func(context.Context, Record) (*http.Response, error)) *logosLink {
	t.Helper()
	root := t.TempDir()
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	t.Setenv("NODE_MANAGER_ORDER_WAIT_S", "")
	t.Setenv("NODE_MANAGER_ORDER_TIMEOUT_MARGIN_S", "")
	t.Setenv("NODE_MANAGER_REPORT_INTERVAL_S", "")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		defer req.Body.Close()
		var body Record
		validEndpoint := req.Method == "POST" && req.URL.Path == "/api/deployments/deployer/report"
		if !validEndpoint || handle == nil || req.Header.Get("Authorization") != "Bearer fixture" || json.NewDecoder(req.Body).Decode(&body) != nil {
			t.Error("unexpected report request")
			return nil, errors.New("invalid request")
		}
		if body["kind"] != "worker" || body["version"] == "" {
			t.Error("missing deployer metadata")
		}
		return handle(req.Context(), body)
	})
	return &logosLink{
		kind: "worker", key: "fixture", directory: filepath.Join(root, "deployments"),
		endpoint: "https://control.invalid/api/deployments/deployer",
		sent:     map[string]sentReport{}, wake: make(chan struct{}, 1),
	}
}

func saveLinkRecord(t *testing.T, l *logosLink, id, phase string) Record {
	t.Helper()
	r := newRecord(l.directory, id, "v2", "test")
	r["from_logos"], r["phase"] = true, phase
	if phase == "done" {
		r["finished_at"], r["outcome"] = utcNow(), "succeeded"
	}
	if err := saveRecord(l.directory, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func linkRecord(t *testing.T, l *logosLink, id string) Record {
	t.Helper()
	r, err := loadRecord(l.directory, id)
	if err != nil || r == nil {
		t.Fatal("missing record", id, err)
	}
	return r
}

func TestLinkReportRetryIncludesTimeSpentWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		var attempts []time.Duration
		l := linkFixture(t, func(ctx context.Context, body Record) (*http.Response, error) {
			attempts = append(attempts, time.Since(start))
			if len(attempts) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			cancel()
			return reportReply(200, `{"acked":["done"]}`)
		})
		saveLinkRecord(t, l, "done", "done")
		l.reporter(ctx)
		// After a 25 s timeout the initial 5 s retry window has already elapsed.
		// Allow one regular 2 s pass before the report is retried.
		if len(attempts) != 2 || attempts[0] != 0 || attempts[1] < 25*time.Second || attempts[1] > 27*time.Second || linkRecord(t, l, "done")["reported_at"] == nil {
			t.Fatal("delayed or lost acknowledgement", attempts)
		}
	})
}

func TestLinkReportBackoffAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var logs bytes.Buffer
		previous := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(previous)
		start := time.Now()
		var times []int
		l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
			times = append(times, int(time.Since(start)/time.Second))
			switch len(times) {
			case 1, 2, 4:
				return reportReply(503, "")
			case 3:
				return reportReply(200, `{"acked":[]}`)
			default:
				cancel()
				return reportReply(200, `{"acked":["done"]}`)
			}
		})
		saveLinkRecord(t, l, "done", "done")
		l.reporter(ctx)
		if !slices.Equal(times, []int{0, 5, 15, 17, 22}) || linkRecord(t, l, "done")["reported_at"] == nil {
			t.Fatal("wrong schedule", times)
		}
		if strings.Count(logs.String(), "answered 503") != 2 {
			t.Fatal("repeated failure was not suppressed until recovery", logs.String())
		}
	})
}

func TestLinkDaemonWaitsForOutstandingDelivery(t *testing.T) {
	for _, tc := range []struct {
		name               string
		duration, wantWait time.Duration
		wantAck            bool
	}{
		{"response in flight", time.Second, time.Second, true},
		{"both requests stalled", 3 * time.Second, 2 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				shutdownLink(t, tc.duration, tc.wantWait, tc.wantAck)
			})
		})
	}
}

func shutdownLink(t *testing.T, duration, wantWait time.Duration, wantAck bool) {
	t.Helper()
	resetManagerLayout(t)
	root := fakeDocker(t, "exit 1")
	t.Setenv("DOCKER_CONFIG", root)
	t.Setenv("NODE_MANAGER_NODE_KEY", "fixture")
	t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	poll, report := make(chan struct{}), make(chan struct{})
	returned := make(chan struct{}, 2)
	l := linkFixture(t, func(ctx context.Context, b Record) (*http.Response, error) {
		close(report)
		<-ctx.Done()
		// The response can arrive while both requests unwind.
		time.Sleep(duration)
		returned <- struct{}{}
		if !wantAck {
			return nil, ctx.Err()
		}
		return reportReply(200, `{"acked":["final"]}`)
	})
	saveLinkRecord(t, l, "final", "done")
	transport := http.DefaultTransport
	http.DefaultTransport = maintenanceTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/poll") {
			defer r.Body.Close()
			close(poll)
			<-r.Context().Done()
			time.Sleep(duration)
			returned <- struct{}{}
			return nil, r.Context().Err()
		}
		return transport.RoundTrip(r)
	})
	stopped := make(chan time.Time, 1)
	go func() {
		<-poll
		<-report
		stopped <- time.Now()
		cancel()
	}()
	code := serveDaemon(ctx)
	if wait := time.Since(<-stopped); code != 0 || wait != wantWait {
		t.Error("wrong shutdown wait", wait, code)
	}
	if got := linkRecord(t, l, "final")["reported_at"] != nil; got != wantAck {
		t.Error("wrong acknowledgement on return", got)
	}
	// Release the synthetic transports even after the shutdown deadline.
	<-returned
	<-returned
	synctest.Wait()
}

func TestLinkReportPartialAcknowledgementAndRestart(t *testing.T) {
	var batches []string
	replies := []string{`{"acked":["a","unknown"]}`, `{}`, `{"acked":"b"}`, `{"acked":["b","c"]}`}
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		var ids []string
		for _, v := range b["deployments"].([]any) {
			ids = append(ids, v.(map[string]any)["id"].(string))
		}
		if _, ok := b["early_download"]; ok {
			t.Error("unexpected early download")
		}
		batches = append(batches, strings.Join(ids, ","))
		if len(batches) > len(replies) {
			t.Fatal("reported again after acknowledgement")
		}
		return reportReply(200, replies[len(batches)-1])
	})
	for _, id := range []string{"a", "b", "c", "old", "cli"} {
		r := saveLinkRecord(t, l, id, "done")
		r["requested_at"] = "2000-01-01T00:00:00Z"
		switch id {
		case "old":
			r["finished_at"] = time.Now().Add(-24*time.Hour - time.Second).Format(time.RFC3339)
		case "cli":
			r["from_logos"] = false
		}
		if err := saveRecord(l.directory, r); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		if i == 1 {
			// Re-open just the persisted state. No in-memory acknowledgement survives.
			l = &logosLink{kind: l.kind, key: l.key, directory: l.directory, endpoint: l.endpoint, sent: map[string]sentReport{}}
		}
		if err := l.report(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"a", "b", "c", "old", "cli"} {
			want := id == "a" || (i >= 3 && (id == "b" || id == "c"))
			if got := linkRecord(t, l, id)["reported_at"] != nil; got != want {
				t.Fatal("wrong acknowledgement", id, i)
			}
		}
	}
	if !slices.Equal(batches, []string{"a,b,c", "b,c", "b,c", "b,c"}) {
		t.Fatal(batches)
	}
}

func TestLinkProgressAtIntervalAndOnChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var phases []string
		var l *logosLink
		l = linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
			items := b["deployments"].([]any)
			phases = append(phases, items[0].(map[string]any)["phase"].(string))
			if len(phases) == 3 {
				// The reply acknowledges a progress snapshot, not the concurrent completion.
				saveLinkRecord(t, l, "step", "done")
			}
			return reportReply(200, `{"acked":["step"]}`)
		})
		r := saveLinkRecord(t, l, "step", "queued")
		send := func() {
			t.Helper()
			if err := l.report(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		send()
		time.Sleep(19 * time.Second)
		send()
		if len(phases) != 1 {
			t.Fatal("early progress", phases)
		}
		time.Sleep(time.Second)
		send()
		r["phase"] = "pulling"
		if err := saveRecord(l.directory, r); err != nil {
			t.Fatal(err)
		}
		send()
		if linkRecord(t, l, "step")["reported_at"] != nil {
			t.Fatal("progress marked the completion as delivered")
		}
		send()
		send()
		if !slices.Equal(phases, []string{"queued", "queued", "pulling", "done"}) {
			t.Fatal(phases)
		}
	})
}

func TestLinkEarlyDownloadSurvivesFailureAndConcurrentUpdate(t *testing.T) {
	var l *logosLink
	var states []string
	l = linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		if len(b["deployments"].([]any)) != 0 {
			t.Fatal("download created an order")
		}
		a := b["early_download"].(map[string]any)
		states = append(states, a["state"].(string))
		if a["id"] != "plan" {
			t.Fatal("wrong plan")
		}
		switch len(states) {
		case 1:
			return nil, errors.New("offline")
		case 2:
			l.mu.Lock()
			l.download = &downloadReport{"plan", "downloaded", ""}
			l.mu.Unlock()
		case 3:
			if a["message"] != "" {
				t.Fatal("incorrect success message")
			}
		case 4:
			if a["message"] != "manifest unknown" {
				t.Fatal("missing failure reason")
			}
		}
		return reportReply(200, "{}")
	})
	l.download = &downloadReport{"plan", "downloading", ""}
	if l.report(t.Context()) == nil {
		t.Fatal("lost transport error")
	}
	for range 3 {
		if err := l.report(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	l.download = &downloadReport{"plan", "failed", "manifest unknown"}
	if err := l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(states, []string{"downloading", "downloading", "downloaded", "failed"}) {
		t.Fatal(states)
	}
}

func TestLinkReporterRecoversFromStoreError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
			cancel()
			return reportReply(200, `{"acked":["step"]}`)
		})
		// A file in place of the deployments directory makes the initial scan fail.
		if err := os.WriteFile(l.directory, []byte("blocked"), 0600); err != nil {
			t.Fatal(err)
		}
		go l.reporter(ctx)
		synctest.Wait()
		if err := os.Rename(l.directory, l.directory+".old"); err != nil {
			t.Fatal(err)
		}
		saveLinkRecord(t, l, "step", "done")
		select {
		case <-ctx.Done():
		case <-time.After(6 * time.Second):
			t.Fatal("reporter did not recover")
		}
		synctest.Wait()
		if linkRecord(t, l, "step")["reported_at"] == nil {
			t.Fatal("lost completion")
		}
	})
}

func TestLinkReportSnapshot(t *testing.T) {
	r := newRecord("deployments", "step", "v2", "test")
	r["phase"], r["outcome"], r["message"] = "done", "succeeded", "now running v2"
	r["cordoned_at"], r["drained_at"] = "2000-01-01T00:00:00Z", "2000-01-01T00:00:42Z"
	r["events"] = []any{map[string]any{"phase": "done", "note": strings.Repeat("ü", 1000)}}
	r["failure_logs"] = "prefix" + strings.Repeat("x", 6000)
	r["shared_key"] = "private"
	got := snapshot(r)
	if got["id"] != "step" || got["phase"] != "done" || got["outcome"] != "succeeded" || got["message"] != r["message"] || got["drain_seconds"] != 42 {
		t.Fatal("incorrect snapshot")
	}
	if got["events"].([]map[string]string)[0]["note"] != strings.Repeat("ü", 300) || got["failure_logs"] != strings.Repeat("x", 6000) {
		t.Fatal("incorrect event or log limit")
	}
	body, err := json.Marshal(got)
	if err != nil || bytes.Contains(body, []byte("key")) || bytes.Contains(body, []byte("private")) {
		t.Fatal("unexpected data in report", err)
	}
}

func TestLinkRedeliveryAfterMissingReply(t *testing.T) {
	calls := 0
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		calls++
		items := b["deployments"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["phase"] != "done" {
			t.Fatal("wrong replay")
		}
		if calls == 1 {
			return nil, context.DeadlineExceeded
		}
		return reportReply(200, `{"acked":["step"]}`)
	})
	orders := Record{"orders": []any{map[string]any{"id": "step", "tag": "v2"}}}
	l.accept(orders)
	r := linkRecord(t, l, "step")
	r["phase"], r["outcome"], r["finished_at"] = "done", "succeeded", utcNow()
	if err := saveRecord(l.directory, r); err != nil {
		t.Fatal(err)
	}
	if l.report(t.Context()) == nil || linkRecord(t, l, "step")["reported_at"] != nil {
		t.Fatal("acknowledged without a reply")
	}
	for range 2 {
		l.accept(orders)
		if linkRecord(t, l, "step")["phase"] != "done" {
			t.Fatal("requeued a completed deployment")
		}
		if err := l.report(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 || linkRecord(t, l, "step")["reported_at"] == nil {
		t.Fatal("incorrect delivery count", calls)
	}
}

func TestLinkAndMaintenanceDeliverSeparateOutcomes(t *testing.T) {
	var maintenanceCalls, linkCalls int
	cli := maintenanceFixture(t, func(call string) (int, string) {
		if call != "report" {
			t.Fatal("unexpected maintenance action", call)
		}
		maintenanceCalls++
		return 200, "{}"
	})
	root := stateDirectory()
	maintenance := http.DefaultTransport
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		items := b["deployments"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != "web" {
			t.Fatal("unexpected deployment sent to Logos")
		}
		linkCalls++
		return reportReply(200, `{"acked":["web"]}`)
	})
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	l.directory = cli.directory
	web := change{l.directory, newRecord(l.directory, "web", "v2", "test")}
	web.Record["from_logos"] = true
	failDeployment(t, web)
	failDeployment(t, cli)
	if err := l.report(t.Context()); err != nil {
		t.Fatal(err)
	}
	if linkRecord(t, l, "order")["reported_at"] != nil {
		t.Fatal("UI response acknowledged a CLI record")
	}
	http.DefaultTransport = maintenance
	reportFinished(t.Context())
	if maintenanceCalls != 1 || linkCalls != 1 || linkRecord(t, l, "order")["reported_at"] == nil || linkRecord(t, l, "web")["reported_at"] == nil {
		t.Fatal("missing or duplicate outcome")
	}
}
