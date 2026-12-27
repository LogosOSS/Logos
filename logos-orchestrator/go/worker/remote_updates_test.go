package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type remoteUpdatesFixture struct {
	approvals []RemoteEntry
	declined  map[string]string
	checked   []string
	failure   error
	passes    int
	open      map[int64]bool
}

func (s *remoteUpdatesFixture) RemoteCodeEntries(context.Context) ([]RemoteEntry, error) {
	s.passes++
	failure := s.failure
	s.failure = nil
	return s.approvals, failure
}
func (s *remoteUpdatesFixture) RemoteCodeRejections(_ context.Context, models []string) (map[string]string, error) {
	s.checked = models
	return s.declined, nil
}

type remoteTransport func(*http.Request) (*http.Response, error)

func (f remoteTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func remoteResponse(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(content))}
}

func updateClient(t *testing.T, store *remoteUpdatesFixture, transport remoteTransport) *RemoteCodeUpdates {
	t.Helper()
	t.Setenv("LOGOS_WEBSERVICE_URL", "https://webservice.test/")
	t.Setenv("LOGOS_INTERNAL_SECRET", "test-secret")
	t.Setenv("HF_TOKEN", "test-hub-token")
	registry := NewRegistry(time.Minute)
	registry.sessions[3] = &session{Snapshot: Snapshot{Provider: 3, Worker: "fixture-node", Heartbeat: time.Now()}}
	c := NewRemoteCodeUpdates(store, registry)
	c.client.Transport = transport
	return c
}

func readRemoteNotice(t *testing.T, r *http.Request, suffix, key string) map[string]any {
	t.Helper()
	if r.URL.String() != "https://webservice.test/internal/notifications"+suffix || r.Method != http.MethodPost ||
		r.Header.Get("Authorization") != "Bearer test-secret" || r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Idempotency-Key") != key {
		t.Fatal(r.URL, r.Method, r.Header.Get("Idempotency-Key"))
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if suffix == "" {
		targets, _ := json.Marshal(body["targets"])
		if string(targets) != `[{"kind":"role","role":"logos_admin"}]` {
			t.Fatal(body)
		}
	}
	return body
}

func TestRemoteCodeUpdateSelectsOneStaleWorkerAndHonoursRejections(t *testing.T) {
	const model = "demo/approval"
	mixed := approvedEntry("demo/mixed", reviewedCommit)
	mixed.Capability["extra_args"] = []string{trustFlag}
	store := &remoteUpdatesFixture{
		approvals: []RemoteEntry{
			{Provider: 9, ConfigEntry: approvedEntry(model, reviewedCommit)},
			{Provider: 1, ConfigEntry: approvedEntry(model, updatedCommit)},
			{Provider: 3, ConfigEntry: approvedEntry(model, reviewedCommit)},
			{Provider: 4, ConfigEntry: approvedEntry("demo/current", updatedCommit)},
			{Provider: 5, ConfigEntry: approvedEntry("demo/rejected", reviewedCommit)},
			{Provider: 6, ConfigEntry: modelArgs("demo/no-pin", trustFlag)},
			{Provider: 7, ConfigEntry: modelArgs("demo/not-approved", "--revision="+reviewedCommit)},
			{Provider: 8, ConfigEntry: mixed},
		},
		declined: map[string]string{"demo/rejected": updatedCommit, model: strings.Repeat("c", 40)},
	}
	var requests []string
	sent := 0
	status := http.StatusOK
	updates := updateClient(t, store, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			if r.Header.Get("Authorization") != "" || r.URL.Scheme != "https" || r.URL.Host != "huggingface.co" {
				t.Fatal("expected a public model lookup")
			}
			requests = append(requests, strings.TrimPrefix(r.URL.Path, "/api/models/"))
			return remoteResponse(200, `{"sha":"`+updatedCommit+`"}`), nil
		}
		sent++
		body := readRemoteNotice(t, r, "", "trust-remote-code-update:"+model+":"+updatedCommit)
		payload := body["payload"].(map[string]any)
		if body["type"] != remoteUpdate || payload["provider_id"] != float64(3) || payload["node"] != "fixture-node" ||
			payload["model"] != model || payload["pinned"] != reviewedCommit || payload["latest"] != updatedCommit {
			t.Fatal(body)
		}
		return remoteResponse(status, "{}"), nil
	})
	count, err := updates.check(t.Context())
	if count != 1 || err != nil || sent != 1 || !slices.Equal(requests, []string{model, "demo/current", "demo/rejected"}) || !slices.Equal(requests, store.checked) {
		t.Fatal(count, err, sent, requests, store.checked)
	}
	status = http.StatusServiceUnavailable
	if count, err := updates.check(t.Context()); count != 0 || err != nil || sent != 2 {
		t.Fatal("failed delivery counted", count, err, sent)
	}
}

func TestRemoteCodeVerdictAndResolution(t *testing.T) {
	const model = "demo/approval"
	var notices []map[string]any
	updates := updateClient(t, nil, func(r *http.Request) (*http.Response, error) {
		path, key := "/resolve", ""
		if len(notices) == 0 {
			path, key = "", "trust-remote-code:3:"+model+":12"
		}
		notices = append(notices, readRemoteNotice(t, r, path, key))
		return remoteResponse(200, "{}"), nil
	})
	registry := updates.registry
	if !registry.AnnounceRemoteCode(t.Context(), 3, model, 12) {
		t.Fatal("notice failed")
	}
	registry.ResolveRemoteCode(t.Context(), 3, model)
	registry.ResolveRemoteCode(t.Context(), 0, model)
	if len(notices) != 3 {
		t.Fatal(notices)
	}
	first, approval, update := notices[0], notices[1], notices[2]
	p := first["payload"].(map[string]any)
	if first["type"] != remoteRequired || p["provider_id"] != float64(3) || p["node"] != "fixture-node" || p["model"] != model {
		t.Fatal(first)
	}
	if approval["type"] != remoteRequired || approval["provider_id"] != float64(3) || approval["model"] != model ||
		update["type"] != remoteUpdate || update["model"] != model || update["provider_id"] != nil {
		t.Fatal(approval, update)
	}
}

func TestRemoteCodeLookupSkipsInaccessibleOrInvalidRepositories(t *testing.T) {
	calls := 0
	updates := updateClient(t, nil, func(r *http.Request) (*http.Response, error) {
		calls++
		switch r.URL.Path {
		case "/api/models/demo/private":
			return remoteResponse(401, "{}"), nil
		case "/api/models/demo/offline":
			return nil, errors.New("offline")
		case "/api/models/demo/short":
			return remoteResponse(200, `{"sha":"main"}`), nil
		case "/api/models/demo/redirect":
			reply := remoteResponse(302, "")
			reply.Header = http.Header{"Location": {"https://elsewhere.test/"}}
			return reply, nil
		default:
			t.Fatal("unexpected lookup", r.URL)
			return nil, nil
		}
	})
	for _, model := range []string{"demo/private", "demo/offline", "demo/short", "demo/redirect", "demo/\x00name", "../outside"} {
		if updates.latest(t.Context(), model) != "" {
			t.Fatal(model)
		}
	}
	if calls != 4 {
		t.Fatal(calls)
	}
}

func TestNextRemoteCheckAtSixAcrossClockChanges(t *testing.T) {
	zone, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		month           time.Month
		day, hour, wait int
	}{
		{time.December, 12, 4, 1}, {time.December, 12, 5, 24}, {time.March, 28, 5, 23}, {time.October, 24, 4, 25},
	} {
		now := time.Date(2026, tc.month, tc.day, tc.hour, 0, 0, 0, time.UTC)
		if delay := nextRemoteCheck(now, zone).Sub(now); delay != time.Duration(tc.wait)*time.Hour {
			t.Fatal(now, delay)
		}
	}
}

func TestRemoteCodeSchedulerRetriesAfterDatabaseFailureAndStops(t *testing.T) {
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", "UTC")
	store := &remoteUpdatesFixture{failure: errors.New("database unavailable")}
	updates := updateClient(t, store, nil)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); updates.Run(ctx) }()
		time.Sleep(31 * time.Hour)
		cancel()
		<-done
		if store.passes != 2 {
			t.Fatal(store.passes)
		}
	})
}

func TestRemoteCodeLongModelKeepsStableRevisionScopedKeys(t *testing.T) {
	var keys []string
	updates := updateClient(t, nil, func(r *http.Request) (*http.Response, error) {
		key := r.Header.Get("Idempotency-Key")
		body := readRemoteNotice(t, r, "", key)
		if key == "" || len(key) > 180 || len([]rune(body["title"].(string))) > 255 {
			t.Fatal(key, body["title"])
		}
		keys = append(keys, key)
		return remoteResponse(200, "{}"), nil
	})
	for _, rev := range []int64{0, 0, 1} {
		if !updates.registry.AnnounceRemoteCode(t.Context(), 7, strings.Repeat("x", 240), rev) {
			t.Fatal("long model rejected")
		}
	}
	if keys[0] != keys[1] || keys[0] == keys[2] {
		t.Fatal(keys)
	}
}
