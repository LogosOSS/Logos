package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestLinkOrderValidationAndRedelivery(t *testing.T) {
	var batches []int
	l := linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		items := b["deployments"].([]any)
		batches = append(batches, len(items))
		return reportReply(200, `{"acked":["step","bad id","reserved","other","bad-tag"]}`)
	})
	for _, reply := range []Record{nil, {}, {"orders": "bad"}} {
		l.accept(reply)
	}
	if len(l.rejected) != 0 || len(l.wake) != 0 {
		t.Fatal("spurious order")
	}
	valid := map[string]any{"id": "step", "tag": "v2", "requested_by": "test", "kind": "worker"}
	l.accept(Record{"orders": []any{
		valid,
		map[string]any{"id": "bad-tag", "tag": "bad tag"},
		map[string]any{"id": "bad id", "tag": "v2"},
		"invalid",
	}})
	l.accept(Record{"orders": []any{
		valid,
		map[string]any{"id": "reserved", "tag": "previous"},
		map[string]any{"id": "other", "kind": "core", "tag": "v2"},
		map[string]any{"id": "step", "tag": "v3"},
	}})
	r := linkRecord(t, l, "step")
	if r["from_logos"] != true || r["requested_by"] != "test" || r["tag"] != "v2" || r["phase"] != "queued" || len(l.wake) != 1 {
		t.Fatal("incorrect or overwritten order")
	}
	if all, err := listRecords(l.directory); err != nil || len(all) != 1 {
		t.Fatal("unexpected orders", err)
	}
	reasons := map[string]string{
		"bad-tag": "invalid image tag", "bad id": "invalid deployment id",
		"reserved": "reserved", "other": "worker host", "step": "already used for tag v2",
	}
	if len(l.rejected) != len(reasons) {
		t.Fatal(l.rejected)
	}
	for _, item := range l.rejected {
		reason, ok := reasons[item["id"]]
		if !ok || !strings.Contains(item["rejected"], reason) {
			t.Fatal("wrong refusal", item)
		}
		delete(reasons, item["id"])
	}
	if err := l.report(t.Context()); err != nil || len(l.rejected) != 0 || !slices.Equal(batches, []int{6}) {
		t.Fatal("missing refusals", err, batches)
	}
}

func TestLinkRejectionSurvivesConcurrentOrder(t *testing.T) {
	var l *logosLink
	refusal := Record{"orders": []any{map[string]any{"id": "other", "tag": "v2", "kind": "core"}}}
	calls := 0
	l = linkFixture(t, func(_ context.Context, b Record) (*http.Response, error) {
		calls++
		items := b["deployments"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["id"] != "other" {
			t.Fatal("missing refusal")
		}
		switch calls {
		case 1:
			return reportReply(200, "{}")
		case 2:
			l.accept(refusal)
		}
		return reportReply(200, `{"acked":["other"]}`)
	})
	l.accept(refusal)
	for range 4 {
		if err := l.report(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 || len(l.rejected) != 0 {
		t.Fatal("lost or repeated refusal", calls)
	}
}

func checkPoll(t *testing.T, req *http.Request, kind, announcement string) {
	t.Helper()
	defer req.Body.Close()
	body, err := io.ReadAll(req.Body)
	var data Record
	if err != nil || json.Unmarshal(body, &data) != nil || req.URL.Path != "/api/deployments/deployer/poll" {
		t.Fatal("incorrect poll")
	}
	if req.Header.Get("Authorization") != "Bearer fixture" || bytes.Contains(body, []byte("fixture")) {
		t.Fatal("credential must only be sent in the header")
	}
	deadline, _ := req.Context().Deadline()
	if data["kind"] != kind || data["wait_s"] != 25.0 || time.Until(deadline) != 40*time.Second {
		t.Fatal("wrong poll settings")
	}
	known, present := data["known_prefetch"]
	if kind == "worker" {
		if !present || known != announcement {
			t.Fatal("wrong announcement", known)
		}
	} else if present {
		t.Fatal("unexpected request for announcements")
	}
}

func TestLinkPollingContractAndRecovery(t *testing.T) {
	for _, kind := range []string{"worker", "core", "agent_worker"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { exerciseLinkPoll(t, kind) })
		})
	}
}

func exerciseLinkPoll(t *testing.T, kind string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	l := linkFixture(t, nil)
	l.kind = kind
	start := time.Now()
	var polls []int
	var logs bytes.Buffer
	before := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(before)
	known := ""
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		checkPoll(t, req, kind, known)
		polls = append(polls, int(time.Since(start)/time.Second))
		switch len(polls) {
		case 1, 2:
			return reportReply(503, "")
		case 3:
			return nil, errors.New("offline")
		case 4:
			known = "invalid"
			return reportReply(200, `{"prefetch":{"id":"invalid","tag":"previous"}}`)
		case 5:
			known = "plan"
			return reportReply(200, `{"prefetch":{"id":"plan","tag":"v2"}}`)
		case 6:
			return reportReply(200, `{"orders":[{"id":"step","tag":"v2"},{"id":"bad","tag":"bad tag"}],"prefetch":{"id":"plan","tag":"v2"}}`)
		default:
			cancel()
			return nil, context.Canceled
		}
	})
	l.intake(ctx)
	if !slices.Equal(polls, []int{0, 5, 15, 35, 36, 37, 38}) || strings.Count(logs.String(), "answered 503") != 1 || !strings.Contains(logs.String(), "offline") {
		t.Fatal(polls, logs.String())
	}
	if linkRecord(t, l, "step")["from_logos"] != true || len(l.rejected) != 1 || len(l.wake) != 1 {
		t.Fatal("poll result not queued")
	}
	if kind == "worker" {
		if l.next == nil || *l.next != (announcement{"plan", "v2"}) {
			t.Fatal("missing announcement")
		}
	} else if l.next != nil {
		t.Fatal("unexpected download")
	}
}

func TestLinkAnnouncementWithdrawalAndInvalidTags(t *testing.T) {
	l := &logosLink{kind: "worker"}
	for _, reply := range []Record{{}, {"prefetch": nil}, {"prefetch": "v2"}, {"prefetch": map[string]any{"tag": "v2"}}} {
		l.accept(Record{"prefetch": map[string]any{"id": "plan", "tag": "v2"}})
		if l.next == nil {
			t.Fatal("missing announcement")
		}
		l.accept(reply)
		if l.next != nil {
			t.Fatal("withdrawn announcement still queued")
		}
		l = &logosLink{kind: "worker"}
	}
	for i, tag := range []string{"", "a b", "-v2", "v2;bad", "previous", "prefetched"} {
		id := fmt.Sprintf("plan-%d", i)
		l.accept(Record{"prefetch": map[string]any{"id": id, "tag": tag}})
		if l.known != id || l.next != nil {
			t.Fatal("bad tag triggered download or lost announcement ID", tag)
		}
	}
}

func TestLinkErrorsAndRetryLimit(t *testing.T) {
	l := linkFixture(t, nil)
	for _, tc := range []struct {
		code             int
		response, detail string
		retry            bool
	}{
		{500, "<html>", "answered 500", true},
		{503, `{"detail":"unavailable"}`, "503: unavailable", true},
		{429, "{}", "429", true},
		{408, "{}", "408", true},
		{401, `{"message":"fixture refused"}`, "401: [redacted] refused", false},
		{404, "{}", "404", false},
		{200, "[]", "not a JSON object", false},
		{200, "null", "not a JSON object", false},
		{200, "<html>", "not JSON", true},
		{0, "", "offline", true},
	} {
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			if tc.code == 0 {
				return nil, errors.New("offline")
			}
			return reportReply(tc.code, tc.response)
		})
		_, err := l.post(t.Context(), "poll", Record{}, time.Second)
		if err == nil || !strings.Contains(err.Error(), tc.detail) || strings.Contains(err.Error(), "fixture") || maintenanceRetryable(err) != tc.retry {
			t.Fatal("wrong error", tc.code, err)
		}
		if tc.code == 500 && err.Error() != "poll answered 500" {
			t.Fatal("unexpected non-JSON detail")
		}
	}
	for count, seconds := range map[int]int{1: 5, 2: 10, 3: 20, 7: 300, 1025: 300, 1_000_000_000: 300} {
		if retryAfter(count, 5*time.Second) != time.Duration(seconds)*time.Second {
			t.Error("retry delay", count)
		}
	}
}
