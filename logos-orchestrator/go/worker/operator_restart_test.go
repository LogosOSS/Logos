package worker

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

const restartBody = `{"provider_id":7,"lane_id":"main"}`

func restartWorker(t *testing.T) (context.Context, Operations, *session, *websocket.Conn) {
	t.Helper()
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	ctx, peer := coldPeer(t, r)
	announceResident(t, ctx, peer, r)
	o := Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"}
	s, _ := o.opSession(7)
	return ctx, o, s, peer
}

func waitRestartHold(t *testing.T, ctx context.Context, r *Registry, s *session, want bool) {
	t.Helper()
	for {
		r.mu.Lock()
		blocked := s.residency.blocked("main")
		changed := r.changeLocked()
		r.mu.Unlock()
		if blocked == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("routing hold", blocked, ctx.Err())
		case <-changed:
		}
	}
}

func TestRestartLaneRequiresReadyUnreservedWorker(t *testing.T) {
	r, s, _ := residentRegistry(t, residentFixture())
	call := operatorRequest(t.Context(), Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	check := func(body string, code int, part string) {
		t.Helper()
		w := call("lanes/restart", body)
		if w.Code != code || !strings.Contains(w.Body.String(), part) || len(s.residency.restarting) != 0 {
			t.Fatal(w.Code, w.Body)
		}
	}
	check(`{}`, 422, "Invalid")
	check(`{"provider_id":8,"lane_id":"main"}`, 503, "not connected")
	check(`{"provider_id":7,"lane_id":"missing"}`, 404, "not found")
	s.HasStatus = false
	check(restartBody, 503, "first status")
	s.HasStatus = true
	r.coldDisabled = true
	check(restartBody, 503, "planner")
	r.coldDisabled = false
	s.calibrating = true
	check(restartBody, 409, "calibrating")
	s.calibrating = false
	for _, model := range []string{"*", "unrelated"} {
		b, err := r.ReserveBenchmark(7, s.ID, model, 123, nil)
		if err != nil {
			t.Fatal(err)
		}
		check(restartBody, 409, "reserved for benchmarks")
		b.Release()
	}
	r.maintenanceOp(7, "step", "cordon", "")
	check(restartBody, 409, "cordoned")
}

func TestRestartWaitsForRuntimeReflectingCommand(t *testing.T) {
	ctx, o, s, peer := restartWorker(t)
	call := operatorRequest(ctx, o)
	runtime := residentFixture()
	sendStatus := func(revision int) {
		t.Helper()
		runtime["lifecycle_revision"] = revision
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": runtime}); err != nil {
			t.Fatal(err)
		}
		for {
			snap, err := o.Registry.Snapshot(7)
			var seen int
			if err == nil && json.Unmarshal(snap.Runtime["lifecycle_revision"], &seen) == nil && seen == revision {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(time.Millisecond):
			}
		}
	}
	sendStatus(2)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- call("lanes/restart", restartBody) }()
	var cmd operatorCommand
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"lane_id": "main", "updates": map[string]any{}, "require_idle": true, "force_restart": true, "from_node_config": true}
	if cmd.Action != "reconfigure_lane" || !reflect.DeepEqual(cmd.Params, want) {
		t.Fatal(cmd)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"lane_id": "main"}, "lifecycle_revision": 4}); err != nil {
		t.Fatal(err)
	}
	if w := <-done; w.Code != 200 || !strings.Contains(w.Body.String(), `"restarted":true`) || !strings.Contains(w.Body.String(), `"lane":{"lane_id":"main"}`) {
		t.Fatal(w.Code, w.Body)
	}
	sendStatus(3)
	if w := call("lanes/restart", restartBody); w.Code != 409 || !strings.Contains(w.Body.String(), "already restarting") {
		t.Fatal(w.Code, w.Body)
	}
	sendStatus(4)
	waitRestartHold(t, ctx, o.Registry, s, false)
}

func TestRestartOutlivesCallerAndAwaitsStatusAfterLateFailure(t *testing.T) {
	ctx, o, s, peer := restartWorker(t)
	w := httptest.NewRecorder()
	o.restartLane(w, httptest.NewRequestWithContext(ctx, "POST", "/", nil), s, "main", time.Second, 0)
	if w.Code != 202 || !strings.Contains(w.Body.String(), `"restarting":true`) {
		t.Fatal(w.Code, w.Body)
	}
	var cmd operatorCommand
	if err := wsjson.Read(ctx, peer, &cmd); err != nil {
		t.Fatal(err)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": false, "error": "spawn failed"}); err != nil {
		t.Fatal(err)
	}
	waitRestartHold(t, ctx, o.Registry, s, true)
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": coldFixture()}); err != nil {
		t.Fatal(err)
	}
	waitRestartHold(t, ctx, o.Registry, s, false)
}

func TestRestartIdleDeadlineAndBenchmarkDuringDrain(t *testing.T) {
	ctx, o, s, _ := restartWorker(t)
	r := o.Registry
	r.mu.Lock()
	s.warm.active["main"] = 2
	r.mu.Unlock()
	w := httptest.NewRecorder()
	o.restartLane(w, httptest.NewRequestWithContext(ctx, "POST", "/", nil), s, "main", 0, time.Second)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "2 request") {
		t.Fatal(w.Code, w.Body)
	}
	waitRestartHold(t, ctx, r, s, false)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- operatorRequest(ctx, o)("lanes/restart", restartBody) }()
	waitRestartHold(t, ctx, r, s, true)
	b, err := r.ReserveBenchmark(7, s.ID, "other", 9, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	r.mu.Lock()
	s.warm.active["main"] = 0
	r.wakeScheduler()
	r.mu.Unlock()
	if w = <-done; w.Code != 409 || !strings.Contains(w.Body.String(), restartReserved) {
		t.Fatal(w.Code, w.Body)
	}
	waitRestartHold(t, ctx, r, s, false)
}

func TestRestartFailureAndDisconnectReleaseReservation(t *testing.T) {
	for _, code := range []int{502, 503} {
		ctx, o, s, peer := restartWorker(t)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- operatorRequest(ctx, o)("lanes/restart", restartBody) }()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil {
			t.Fatal(err)
		}
		if code == 502 {
			if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true, "result": map[string]any{"ok": false, "error": "spawn failed"}}); err != nil {
				t.Fatal(err)
			}
		} else {
			peer.CloseNow()
		}
		if w := <-done; w.Code != code || code == 502 && !strings.Contains(w.Body.String(), "spawn failed") {
			t.Fatal(w.Code, w.Body)
		}
		peer.CloseNow()
		waitRestartHold(t, ctx, o.Registry, s, false)
	}
}
