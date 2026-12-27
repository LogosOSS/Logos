package worker

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func (s *remoteUpdatesFixture) OpenPinNotices(context.Context) (map[int64]bool, error) {
	if s.open == nil {
		s.open = make(map[int64]bool)
	}
	return maps.Clone(s.open), nil
}

func TestRemoteCodePinChecksNotifyAdminsOncePerInvalidConfiguration(t *testing.T) {
	const model = "demo/model"
	mixed := approvedEntry(model, reviewedCommit)
	mixed.Capability["extra_args"] = []any{"--trust_remote_code", "--revision=" + reviewedCommit, "--code-revision=" + updatedCommit}
	store := &remoteUpdatesFixture{approvals: []RemoteEntry{
		{Provider: 3, ConfigID: 10, ConfigEntry: modelArgs(model, trustFlag)},
		{Provider: 7, ConfigID: 11, ConfigEntry: mixed},
		{Provider: 8, ConfigID: 12, ConfigEntry: approvedEntry(model, reviewedCommit)},
		{Provider: 9, ConfigID: 13, ConfigEntry: modelArgs("demo/other", "--revision=main")},
	}}
	var keys []string
	updates := updateClient(t, store, func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/resolve-config") {
			notice := readRemoteNotice(t, r, "/resolve-config", "")
			delete(store.open, int64(notice["config_id"].(float64)))
			return remoteResponse(http.StatusOK, "{}"), nil
		}
		key := r.Header.Get("Idempotency-Key")
		notice := readRemoteNotice(t, r, "", key)
		keys = append(keys, key)
		payload := notice["payload"].(map[string]any)
		if notice["type"] != remoteRequired || payload["model"] != model || payload["node"] == "" ||
			!strings.Contains(key, "trust-remote-code-config:") || !strings.Contains(notice["body"].(string), "Review model") {
			t.Fatal(notice)
		}
		if payload["provider_id"] == float64(7) && len(keys) == 2 {
			return remoteResponse(http.StatusServiceUnavailable, ""), nil
		}
		store.open[int64(payload["config_id"].(float64))] = true
		return remoteResponse(http.StatusOK, "{}"), nil
	})
	if err := updates.checkPins(t.Context()); err == nil || len(store.open) != 1 || len(keys) != 2 {
		t.Fatal(store.open, err, keys)
	}
	store.failure = errors.New("database unavailable")
	if err := updates.checkPins(t.Context()); err == nil || len(store.open) != 1 {
		t.Fatal(store.open, err)
	}
	if err := updates.checkPins(t.Context()); err != nil || len(store.open) != 2 || !slices.Equal(keys, []string{
		"trust-remote-code-config:3:demo/model:10", "trust-remote-code-config:7:demo/model:11", "trust-remote-code-config:7:demo/model:11",
	}) {
		t.Fatal(store.open, err, keys)
	}
	store.approvals = store.approvals[:1]
	if err := updates.checkPins(t.Context()); err != nil || len(store.open) != 1 || len(keys) != 3 {
		t.Fatal("sent again or retained removed configuration", store.open, err, keys)
	}
	store.approvals[0].ConfigID++
	if err := updates.checkPins(t.Context()); err != nil || len(keys) != 4 || keys[3] == keys[0] || store.checked != nil || !store.open[11] {
		t.Fatal("new configuration missed or consulted Hub rejections", err, keys)
	}
}

func TestPinScanRetriesResolutionAfterSaveRacesWithPublication(t *testing.T) {
	const model = "demo/concurrent"
	store := &remoteUpdatesFixture{approvals: []RemoteEntry{{Provider: 3, ConfigID: 10, ConfigEntry: modelArgs(model, trustFlag)}}}
	calls := 0
	updates := updateClient(t, store, func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			readRemoteNotice(t, r, "", "trust-remote-code-config:3:demo/concurrent:10")
			// An admin finishes the save before the late publication reaches the inbox.
			store.approvals[0].ConfigEntry = approvedEntry(model, reviewedCommit)
			store.open[10] = true
		} else {
			if body := readRemoteNotice(t, r, "/resolve-config", ""); body["config_id"] != float64(10) {
				t.Fatal(body)
			}
			if calls == 2 {
				return remoteResponse(http.StatusServiceUnavailable, ""), nil
			}
			delete(store.open, 10)
		}
		return remoteResponse(http.StatusOK, "{}"), nil
	})
	for _, wantFailure := range []bool{false, true, false, false} {
		if err := updates.checkPins(t.Context()); (err != nil) != wantFailure {
			t.Fatal(calls, err)
		}
	}
	if calls != 3 || len(store.open) != 0 {
		t.Fatal(calls, store.open)
	}
}

func TestOpenPinNoticesOnlyIncludesUnresolvedConfigurationNotices(t *testing.T) {
	pg := Postgres{DB: operatorDB(t)}
	title := randomID()
	t.Cleanup(func() { pg.DB.Exec("DELETE FROM notifications WHERE title=$1", title) })
	_, err := pg.DB.Exec(`INSERT INTO notifications(type,title,source,payload,resolved) VALUES
		('trust_remote_code_required',$1,'orchestrator','{"config_id":321}',false),
		('trust_remote_code_required',$1,'orchestrator','{"config_id":322}',true),
		('trust_remote_code_required',$1,'orchestrator','{"provider_id":33}',false),
		('trust_remote_code_update',$1,'orchestrator','{"config_id":323}',false)`, title)
	if err != nil {
		t.Fatal(err)
	}
	if open, err := pg.OpenPinNotices(t.Context()); err != nil || !open[321] || open[322] || open[323] {
		t.Fatal(open, err)
	}
}

func TestRemoteCodePinChecksStartImmediatelyRetryAndStop(t *testing.T) {
	store := &remoteUpdatesFixture{
		failure:   errors.New("database starting"),
		approvals: []RemoteEntry{{Provider: 3, ConfigID: 10, ConfigEntry: modelArgs("demo/new", trustFlag)}},
	}
	var calls []time.Time
	updates := updateClient(t, store, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Error("pin check contacted the Hub")
		}
		calls = append(calls, time.Now())
		store.open[10] = true
		return remoteResponse(http.StatusOK, "{}"), nil
	})
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		start := time.Now()
		go func() { defer close(done); updates.RunPinChecks(ctx) }()
		time.Sleep(11 * time.Minute)
		cancel()
		<-done
		if len(calls) != 1 || calls[0].Sub(start) != 30*time.Second || store.passes != 4 {
			t.Fatal(calls, store.passes)
		}
	})
}
