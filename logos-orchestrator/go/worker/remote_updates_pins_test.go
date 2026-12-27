package worker

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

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
		key := r.Header.Get("Idempotency-Key")
		notice := readRemoteNotice(t, r, "", key)
		keys = append(keys, key)
		payload := notice["payload"].(map[string]any)
		if notice["type"] != remoteRequired || payload["model"] != model || payload["node"] == "" ||
			!strings.Contains(key, "trust-remote-code-config:") || !strings.Contains(notice["body"].(string), "--code-revision") {
			t.Fatal(notice)
		}
		if payload["provider_id"] == float64(7) && len(keys) == 2 {
			return remoteResponse(http.StatusServiceUnavailable, ""), nil
		}
		return remoteResponse(http.StatusOK, "{}"), nil
	})
	sent, err := updates.checkPins(t.Context(), nil)
	if err == nil || len(sent) != 1 || len(keys) != 2 {
		t.Fatal(sent, err, keys)
	}
	store.failure = errors.New("database unavailable")
	sent, err = updates.checkPins(t.Context(), sent)
	if err == nil || len(sent) != 1 {
		t.Fatal(sent, err)
	}
	sent, err = updates.checkPins(t.Context(), sent)
	if err != nil || len(sent) != 2 || !slices.Equal(keys, []string{
		"trust-remote-code-config:3:demo/model:10", "trust-remote-code-config:7:demo/model:11", "trust-remote-code-config:7:demo/model:11",
	}) {
		t.Fatal(sent, err, keys)
	}
	store.approvals = store.approvals[:1]
	sent, err = updates.checkPins(t.Context(), sent)
	if err != nil || len(sent) != 1 || len(keys) != 3 {
		t.Fatal("sent again or retained removed configuration", sent, err, keys)
	}
	store.approvals[0].ConfigID++
	if _, err := updates.checkPins(t.Context(), sent); err != nil || len(keys) != 4 || keys[3] == keys[0] || store.checked != nil {
		t.Fatal("new configuration missed or consulted Hub rejections", err, keys)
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
