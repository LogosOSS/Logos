package main

import (
	"context"
	"encoding/json"
	"logos.local/agent/capacity"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type capacityFixture struct {
	controlsFixture
	policy localPolicy
	counts map[string]int
	queued map[bool]json.RawMessage
}

func (f *capacityFixture) sessionCounts(context.Context) (map[string]int, error) {
	return f.counts, nil
}
func (f *capacityFixture) workerRead(ctx context.Context, worker, op string, args map[string]any) (json.RawMessage, error) {
	if op == "next_queued_session" {
		return f.queued[args["remote"].(bool)], nil
	}
	return f.controlsFixture.workerRead(ctx, worker, op, args)
}
func (f *capacityFixture) localModels(context.Context) localPolicy { return f.policy }
func TestOperatorCapacityFollowsTheLocalAndRemoteBudgets(t *testing.T) {
	f := &capacityFixture{controlsFixture: controlsFixture{state: json.RawMessage(`{"mode":"running"}`), worker: &runnerStatus{Owner: "worker", Healthy: true, Last: time.Unix(1000, 0), Limits: testWorkerResources()}}, policy: localPolicy{OK: true, Detail: "permitted", lane: map[capacity.Deployment]bool{{Provider: "1", Model: "7"}: true}, identity: "12"}, counts: map[string]int{"running": 1, "queued": 2}, queued: map[bool]json.RawMessage{false: json.RawMessage("null"), true: json.RawMessage("null")}}
	f.worker.Limits.CloudRelay = true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/logosdb/scheduler_state" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Errorf("scheduler credential or route mismatch")
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"logosnode":{"providers":{"1":{"models":{"7":{"loaded":true,"max_capacity":10,"active":4,"active_by_api_key":{"12":1}}}}}}}`))
	}))
	defer server.Close()
	t.Setenv("LOGOS_ORCHESTRATOR_URL", server.URL)

	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	api := setup(t, f, "/unused")
	t.Setenv("LOGOS_INTERNAL_SECRET", "fixture")
	run := func() map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", "/capacity", nil))
		var data map[string]any
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &data) != nil {
			t.Fatal(w.Code, w.Body)
		}
		return data
	}
	result := run()
	if result["may_start"] != true || result["remote_may_start"] != true || result["own_slots"] != 1.0 || result["other_slots"] != 3.0 || result["load"] != 0.4 {
		t.Fatal(result)
	}
	f.queued[false] = json.RawMessage(`{"memory_override_mb":5000}`)
	if result = run(); result["may_start"] != false || !strings.HasPrefix(result["reason"].(string), "The requested 5000 MiB exceeds") || result["max_parallel"] != 8.0 {
		t.Fatal(result)
	}
	f.queued[false] = json.RawMessage("null")
	f.counts["starting"] = 4
	if result = run(); result["remote_may_start"] != false || !strings.Contains(result["remote_reason"].(string), "parallel session limit") {
		t.Fatal(result)
	}
	f.worker.Limits.CloudRelay = false
	f.policy.OK = false
	f.policy.Detail = "key unavailable"
	if result = run(); !strings.HasPrefix(result["reason"].(string), "key unavailable.") || !strings.Contains(result["remote_reason"].(string), "relay is not configured") {
		t.Fatal(result)
	}
	f.worker = nil
	if result = run(); !strings.Contains(result["remote_reason"].(string), "No agent worker has connected") {
		t.Fatal(result)
	}
}
func TestCapacityExplainsRunnerLimits(t *testing.T) {
	worker := &runnerStatus{Healthy: true}
	budget, host := 1024, 1200
	v := controlView{Budget: &budget, Host: &host, Mode: "paused", Reason: "review", Memory: 2048}
	if v.admissionReason(worker, nil) != "the runner is paused (review)" {
		t.Fatal(v)
	}
	v.Mode = "draining"
	if !strings.Contains(v.admissionReason(worker, nil), "draining: no new sessions (review)") {
		t.Fatal(v)
	}
	v.Mode = "running"
	if !strings.Contains(v.admissionReason(worker, nil), "1024 MiB of 1200 MiB on the host") {
		t.Fatal(v)
	}
	zero := int64(0)
	v.Override = &zero
	if v.admissionReason(worker, nil) != "the parallel ceiling is set to zero" {
		t.Fatal(v)
	}
	v.Override = nil
	v.Parallel = 5
	v.Memory = 512
	v.Reserved = 800
	if !strings.Contains(v.admissionReason(worker, nil), "800 of 1024 MiB are reserved") {
		t.Fatal(v)
	}
}

func TestCapacityChecksHostLimitForDefaultAndCustomSessionMemory(t *testing.T) {
	worker := &runnerStatus{Healthy: true}
	budget, host := 12288, 11600
	view := controlView{Budget: &budget, Host: &host, Mode: "running", Memory: 12288, Parallel: 1}
	const blocked = "The requested 12288 MiB exceeds the worker limit of 11600 MiB"
	if reason := view.admissionReason(worker, nil); reason != blocked {
		t.Errorf("default above host limit: %q", reason)
	}
	fits, exceeds := int64(host), int64(budget)
	if reason := view.admissionReason(worker, &fits); reason != "" {
		t.Errorf("override at host limit: %q", reason)
	}
	view.Memory = fits
	if reason := view.admissionReason(worker, nil); reason != "" {
		t.Errorf("default at host limit: %q", reason)
	}
	if reason := view.admissionReason(worker, &exceeds); reason != blocked {
		t.Errorf("override above host limit: %q", reason)
	}
}
