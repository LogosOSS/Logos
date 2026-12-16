package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type controlsFixture struct {
	fixtureStore
	worker *runnerStatus
	state  json.RawMessage
	last   controlsUpdate
	reads  int
}

func (f *controlsFixture) saveControls(_ context.Context, u controlsUpdate, _ string) error {
	f.last = u
	return f.check
}
func (f *controlsFixture) workerRead(_ context.Context, _, op string, _ map[string]any) (json.RawMessage, error) {
	if op == "get_controls" {
		f.reads++
		return f.state, f.check
	}
	return json.RawMessage("50"), nil
}
func (f *controlsFixture) runner(context.Context) (*runnerStatus, error) { return f.worker, nil }
func testWorkerResources() resources {
	mem, budget, host := 1024, 4096, 8192
	return resources{SessionMemory: &mem, Budget: &budget, Host: &host, Held: 12}
}
func TestControlsHoldPauseAndExposeWorkerLimits(t *testing.T) {
	f := &controlsFixture{state: json.RawMessage(`{"mode":"running","session_memory_mb":2048,"max_parallel":7}`), worker: &runnerStatus{Healthy: true, Owner: "worker", Limits: testWorkerResources()}}
	api := setup(t, f, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	request := func(method, body string, want int) controlView {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(method, "/controls", strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%d: %s", w.Code, w.Body)
		}
		var result controlView
		if want == 200 && json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal(w.Body)
		}
		return result
	}
	f.check = errors.New("offline")
	if v := request("GET", "", 200); v.Mode != "paused" || v.Admits {
		t.Fatal(v)
	}
	f.check = nil
	v := request("GET", "", 200)
	if v.Parallel != 2 || v.Available != 2 || v.Reserved != 62 || !v.Admits {
		t.Fatal(v)
	}
	request("GET", "", 200)
	if f.reads != 2 {
		t.Fatal(f.reads)
	}
	f.check = errors.New("offline")
	api.controlsCache.until = time.Time{}
	if v = request("GET", "", 200); !v.Admits {
		t.Fatal(v)
	}
	f.check = nil
	request("POST", `{"mode":"running","reason":"old","clear_max_parallel":true,"max_parallel":99,"session_memory_mb":512}`, 200)
	if f.last.Mode == nil || *f.last.Mode != "running" || f.last.Reason != "" || !f.last.SetParallel || f.last.Parallel != nil || *f.last.Memory != 512 {
		t.Fatal(f.last)
	}
	for _, body := range []string{"[]", `{"mode":"x"}`, `{"session_memory_mb":12}`, `{"max_parallel":101}`, `{"reason":null}`, `{"clear_max_parallel":"bad"}`} {
		request("POST", body, 422)
	}
	f.worker = nil
	v = request("GET", "", 200)
	if v.Admits || v.Budget != nil || v.Parallel != 0 {
		t.Fatal(v)
	}
}
func TestStorageAcceptsOnlyScopedWorkerReplies(t *testing.T) {
	f := &controlsFixture{}
	api := setup(t, f, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	fetch := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", "/workspace-storage", nil))
		return w
	}
	w := fetch()
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"workspace_used_bytes":{}`) {
		t.Fatal(w.Body)
	}
	f.worker = &runnerStatus{Healthy: true, Owner: fixtureWorker, Limits: testWorkerResources()}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- fetch() }()
	var commands []workerCommand
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline) && len(commands) == 0; {
		commands = api.commands.take(fixtureWorker)
		if len(commands) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if len(commands) != 1 || commands[0].Operation != "storage" {
		t.Fatal(commands)
	}
	r := request("/worker/v1/replies/"+commands[0].ID+"?code=200", `{"artifact_filesystem":{"total_bytes":80,"available_bytes":15},"workspace_used_bytes":{"5":null,"7":16},"ignored":8}`)
	out := httptest.NewRecorder()
	api.ServeHTTP(out, r)
	if out.Code != 200 {
		t.Fatal(out.Body)
	}
	w = <-done
	if w.Code != 200 || strings.Contains(w.Body.String(), "ignored") || !strings.Contains(w.Body.String(), `"5":null`) {
		t.Fatal(w.Body)
	}
	for _, input := range []string{"null", "{}", `{"workspace_used_bytes":null}`, `{"artifact_filesystem":{"total_bytes":0,"available_bytes":1}}`, `{"workspace_used_bytes":{"bad":1}}`} {
		_, ok := parseUsage([]byte(input))
		if ok != (input == "{}") {
			t.Fatal(input, ok)
		}
	}
}
func testControlsSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`ALTER TABLE agent_controls ADD PRIMARY KEY(id);
 UPDATE agent_worker_registry SET last_contact=now(),ready=true,resources='{"max_parallel":8,"session_memory_mb":512,"budget_mb":4096}'`); err != nil {
		t.Fatal(err)
	}
	worker, err := d.runner(ctx)
	if err != nil || worker == nil || !worker.Healthy || !worker.Limits.CloudRelay || *worker.Limits.Budget != 4096 {
		t.Fatal(worker, err)
	}
	if _, err := d.Exec("UPDATE agent_worker_registry SET last_contact=now()-interval '31 seconds'"); err != nil {
		t.Fatal(err)
	}
	worker, err = d.runner(ctx)
	if err != nil || worker.Healthy {
		t.Fatal(worker, err)
	}
	counts, err := d.sessionCounts(ctx)
	if err != nil || len(counts) == 0 {
		t.Fatal(counts, err)
	}
	mode := "draining"
	limit := int64(2)
	if err := d.saveControls(ctx, controlsUpdate{Mode: &mode, Reason: "maintenance", Parallel: &limit, SetParallel: true}, "first"); err != nil {
		t.Fatal(err)
	}
	if err := d.saveControls(ctx, controlsUpdate{SetParallel: true}, "second"); err != nil {
		t.Fatal(err)
	}
	raw, err := d.workerRead(ctx, "", "get_controls", nil)
	var state persistedControls
	if err != nil || json.Unmarshal(raw, &state) != nil || state.Mode != "draining" || state.Reason != "maintenance" || state.Parallel != nil || state.By != "second" {
		t.Fatal(string(raw), err)
	}
}

func TestMemoryBudgetControlsSessionAndWorkspaceCeilings(t *testing.T) {
	f := &controlsFixture{worker: &runnerStatus{Healthy: true, Limits: testWorkerResources()}}
	api := setup(t, f, "/unused")
	state := persistedControls{Mode: "running"}
	if triggerCeiling(state, nil) != 10 {
		t.Fatal("unbudgeted workspace queue")
	}
	*f.worker.Limits.Budget = 24576
	view, err := api.runnerControls(t.Context(), state, f.worker)
	if err != nil || !view.Admits || view.Available != 24 || view.Parallel != 24 || triggerCeiling(state, f.worker) != 24 {
		t.Fatal(view, err)
	}
	override := int64(4096)
	if view.parallelFor(&override) != 48 {
		t.Fatal("mixed sessions use actual reservations")
	}
	cap := int64(3)
	state.Memory, state.Parallel = &override, &cap
	view, err = api.runnerControls(t.Context(), state, f.worker)
	if err != nil || view.Available != 6 || view.Parallel != 3 || view.parallelFor(&override) != 3 || triggerCeiling(state, f.worker) != 3 {
		t.Fatal(view, err)
	}
	view, err = api.runnerControls(t.Context(), state, nil)
	if err != nil || view.Admits || view.parallelFor(&override) != 0 {
		t.Fatal(view, err)
	}
}
