package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func parallelLoadFixture() map[string]any {
	f := simpleFixture()
	f["lanes"] = []any{}
	f["max_lanes"] = 2
	devices := f["devices"].(map[string]any)
	devices["devices"].([]any)[0].(map[string]any)["memory_free_mb"] = 24000
	devices["free_memory_mb"] = 48000
	f["model_profiles"].(map[string]any)["resident"].(map[string]any)["host_ram_mb"] = 4096
	return f
}

type manualOutcome struct {
	ID     string `json:"load_id"`
	Lane   string `json:"lane_id"`
	Status string
	Reason string
}

func manualAnswer(t *testing.T, w *httptest.ResponseRecorder, code int) manualOutcome {
	t.Helper()
	var result manualOutcome
	if w.Code != code || json.Unmarshal(w.Body.Bytes(), &result) != nil {
		t.Fatalf("unexpected load response %d: %s", w.Code, w.Body)
	}
	return result
}

func TestParallelManualLoadOutcomes(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	f := parallelLoadFixture()
	ctx, peer := coldPeerWithStatus(t, r, f, "resident")
	call := operatorRequest(ctx, Operations{Registry: r, Store: &laneOpsFixture{}, Secret: "ops"})
	for {
		if snap, e := r.Snapshot(7); e == nil && snap.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	const add = `{"provider_id":7,"lane":{"model":"resident"}}`
	// No command has been acknowledged and no worker status has caught up.
	first := manualAnswer(t, call("lanes/add", add), 202)
	last := manualAnswer(t, call("lanes/add", add), 202)
	if first.ID == "" || last.ID == "" || first.ID == last.ID || first.Lane != "planner-resident" || last.Lane != "planner-resident-2" {
		t.Fatalf("expected separate reservations, got %+v and %+v", first, last)
	}
	if w := call("lanes/add", add); w.Code != 409 {
		t.Fatalf("double allocation: %d %v", w.Code, w.Body)
	}
	commands := map[string]operatorCommand{}
	for range 2 {
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "add_lane" {
			t.Fatal(cmd, err)
		}
		commands[cmd.Params["lane_id"].(string)] = cmd
	}
	if commands[first.Lane].Params["gpu_devices"] != "0" || commands[last.Lane].Params["gpu_devices"] != "1" {
		t.Fatal(commands)
	}
	status := func(model, id string) manualOutcome {
		body := fmt.Sprintf(`{"provider_id":7,"model":%q,"load_id":%q}`, model, id)
		return manualAnswer(t, call("lanes/load_status", body), 200)
	}
	wait := func(attempt manualOutcome, want string) {
		t.Helper()
		for {
			got := status("resident", attempt.ID)
			if got.Status == want && got.ID == attempt.ID && got.Lane == attempt.Lane {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("wanted %s for %+v, got %+v", want, attempt, got)
			case <-time.After(time.Millisecond):
			}
		}
	}
	if got := status("other", first.ID); got.Status != "unknown" {
		t.Fatalf("another model exposed the attempt: %+v", got)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": commands[last.Lane].ID, "success": false, "error": "engine refused"}); err != nil {
		t.Fatal(err)
	}
	wait(last, "failed")
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": commands[first.Lane].ID, "success": true}); err != nil {
		t.Fatal(err)
	}
	wait(first, "running")
	f["lanes"] = []any{map[string]any{"lane_id": first.Lane, "model": "resident", "gpu_devices": "0", "runtime_state": "loaded"}}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); err != nil {
		t.Fatal(err)
	}
	wait(first, "succeeded")
	if got := status("resident", ""); got.ID != last.ID || got.Status != "failed" || got.Reason != "engine refused" {
		t.Fatalf("older completion changed latest result: %+v", got)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[7]; s.cold != nil || len(s.manualPending) != 0 {
		t.Fatal("terminal loads still hold reservations")
	}
}

func TestManualLoadBesideAutomaticPlacement(t *testing.T) {
	for _, model := range []string{"resident", "org/model"} {
		t.Run(model, func(t *testing.T) {
			f := parallelLoadFixture()
			r, s, _ := residentRegistry(t, f)
			primary := s.requestPlan("resident")
			if primary == nil {
				t.Fatal("no initial placement")
			}
			s.cold = primary
			f["lanes"] = []any{map[string]any{"model": "resident", "lane_id": primary.lane, "gpu_devices": "0", "runtime_state": "starting"}}
			simpleReport(t, s, f, time.Now())
			second, reason := r.reserveManual(s, model, 0)
			if reason != "" || second == nil || second.lane == primary.lane || second.params["gpu_devices"] != "1" {
				t.Fatal(second, reason)
			}
			if !s.loadingLane(second.lane) || !s.loadingLane(primary.lane) || !s.ownsLoad(second) {
				t.Fatal("unconfirmed lane can be booked")
			}
			// A refused first command releases its name and GPU while the
			// independent manual command is still waiting to be sent.
			s.releaseLoad(primary)
			f["lanes"] = []any{}
			simpleReport(t, s, f, time.Now())
			if s.cold != second || !s.recheckLoad(second, s.planManualLoad(model, 0, second)) {
				t.Fatal("independent load lost its original placement")
			}
			s.releaseLoad(second)
			if s.cold != nil || s.pendingHost("other") != 0 {
				t.Fatal("released copy still reserves resources")
			}
		})
	}
}

func TestParallelManualLoadLimits(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"lane count", func(f map[string]any) { f["max_lanes"] = 1 }},
		{"host RAM", func(f map[string]any) { f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + 8191 }},
		{"allowed GPU", func(f map[string]any) { f["gpu_devices"] = "0" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := parallelLoadFixture()
			tc.change(f)
			r, s, _ := residentRegistry(t, f)
			first, reason := r.reserveManual(s, "resident", 0)
			if reason != "" || first == nil {
				t.Fatal(first, reason)
			}
			if p, why := r.reserveManual(s, "resident", 0); p != nil || why == "" {
				t.Fatal("placement exceeded capacity", p)
			}
			if !s.ownsLoad(first) || s.pendingHost("other") != 4096 {
				t.Fatal("rejection changed the original reservation")
			}
		})
	}
}

func TestManualLoadPreservesPendingRestore(t *testing.T) {
	r, s, _ := residentRegistry(t, parallelLoadFixture())
	s.restorePending = true
	if p, why := r.reserveManual(s, "resident", 0); p != nil || why != "" || s.cold != nil {
		t.Fatal("manual request must wait for the first lock snapshot", p, why)
	}
	s.restorePending = false
	pins := map[string]restorePin{"planner-resident": {model: "resident", gpus: []int{0}}}
	s.restorePins = map[string]map[string]restorePin{"*": pins, "planner-resident": pins}
	p, why := r.reserveManual(s, "resident", 0)
	if p == nil || p.params["gpu_devices"] != "1" || p.lane != "planner-resident-2" {
		t.Fatal("lost the saved lane ID or GPU", p, why)
	}
	if next, _ := r.reserveManual(s, "resident", 0); next != nil {
		t.Fatal("the second request consumed the pending restore's slot")
	}
}

func TestManualLoadRequiresKnownDisjointStartup(t *testing.T) {
	for _, selection := range []string{"", "0", "0,1"} {
		t.Run("starting on "+selection, func(t *testing.T) {
			f := parallelLoadFixture()
			f["lanes"] = []any{map[string]any{"lane_id": "busy", "model": "resident", "gpu_devices": selection, "runtime_state": "starting"}}
			_, s, _ := residentRegistry(t, f)
			p := manualPlan(s, "resident", 0)
			if selection == "0" {
				if p == nil || p.params["gpu_devices"] != "1" {
					t.Fatal("missed independent GPU", p)
				}
			} else if p != nil {
				t.Fatal("cannot establish disjoint placement", p)
			}
		})
	}
}
