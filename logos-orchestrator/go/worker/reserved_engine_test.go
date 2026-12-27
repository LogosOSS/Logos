package worker

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func reservedEngineFixture() map[string]any {
	data := coldFixture()
	data["devices"] = map[string]any{"mode": "none", "telemetry_available": false}
	data["reserved_engine_lane_id"] = "engine"
	data["lanes"] = []any{lockedSleeper("engine", "")}
	data["model_profiles"] = map[string]any{"org/model": map[string]any{
		"engine": "vllm", "residency_source": "calibrated", "base_residency_mb": 4000, "loaded_vram_mb": 3800,
	}}
	return data
}

func TestReservedEngineWakesThroughWorkerBridgeWithoutExposingFreeCapacity(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.ColdGuards = coldGuardsFunc(func(_ context.Context, id int64, model, lane string, replace bool) (bool, error) {
		return id == 7 && model == "org/model" && lane == "engine" && !replace, nil
	})
	data := reservedEngineFixture()
	ctx, peer := coldPeerWithStatus(t, r, data, "org/model")
	result := make(chan *WarmLease, 1)
	go func() {
		lease, _ := r.AcquireWarm(ctx, []int64{7}, "org/model", 1)
		result <- lease
	}()
	var cmd struct {
		Action string
		ID     string `json:"cmd_id"`
		Params map[string]any
	}
	if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "wake_lane" || cmd.Params["lane_id"] != "engine" {
		t.Fatal(cmd, err)
	}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true}); err != nil {
		t.Fatal(err)
	}
	data["lanes"] = []any{map[string]any{"lane_id": "engine", "model": "org/model", "runtime_state": "loaded", "sleep_state": "awake"}}
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": data}); err != nil {
		t.Fatal(err)
	}
	select {
	case lease := <-result:
		if lease == nil || lease.Lane != "engine" {
			t.Fatal("no serving lane after wake")
		}
		defer lease.Release()
		if free := lease.AvailableVRAMMB(24000); free == nil || *free != 0 {
			t.Fatal("GPU reported as available on a worker with an attached engine")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestReservedEngineChecksLaneAndCalibrationBeforeWake(t *testing.T) {
	data := reservedEngineFixture()
	_, s, _ := residentRegistry(t, data)
	s.mergeLock("engine", lockRevision{10, true})
	if !s.canWakeLockedLane(s.residency.rows[0], 10) {
		t.Fatal("locked sleeper cannot use its reserved GPU")
	}
	for name, change := range map[string]func(lane, profile map[string]any){
		"other lane":   func(l, p map[string]any) { l["lane_id"] = "other" },
		"other model":  func(l, p map[string]any) { l["model"] = "other" },
		"cold":         func(l, p map[string]any) { l["runtime_state"] = "cold" },
		"awake":        func(l, p map[string]any) { l["sleep_state"] = "awake" },
		"busy":         func(l, p map[string]any) { l["active_requests"] = 1 },
		"transition":   func(l, p map[string]any) { l["transition"] = "waking" },
		"no footprint": func(l, p map[string]any) { p["base_residency_mb"] = 0 },
		"stale":        func(l, p map[string]any) { p["calibration_stale"] = true },
		"unsupported":  func(l, p map[string]any) { p["calibration_unsupported"] = true },
		"estimated":    func(l, p map[string]any) { p["residency_source"] = "hf" },
	} {
		t.Run(name, func(t *testing.T) {
			data := reservedEngineFixture()
			change(data["lanes"].([]any)[0].(map[string]any), data["model_profiles"].(map[string]any)["org/model"].(map[string]any))
			_, s, _ := residentRegistry(t, data)
			if p := planCold(s, "org/model"); p != nil {
				t.Fatalf("unsafe proposal %#v", p)
			}
		})
	}
}

func TestReservedEnginePreventsReplacementAndCalibration(t *testing.T) {
	// Even a stale GPU reading must not permit a second allocation.
	data := coldFixture()
	data["reserved_engine_lane_id"] = "engine"
	r, s, _ := residentRegistry(t, data)
	if planCold(s, "org/model") != nil || planPlacement(s, "org/model", true) != nil || manualPlan(s, "org/model", 0) != nil || r.manualRejection(s, "org/model") == "" {
		t.Fatal("accepted load while the engine owns the GPU")
	}
	if r.canRestore(s, &restoreWork{command: "add_lane", model: "org/model", id: "other"}, &residencyAction{}) {
		t.Fatal("attempted to restore a missing lane onto the engine's GPU")
	}
	for _, action := range []string{"start_calibration_session", "stop_calibration_session", "get_calibration_status"} {
		s.actions[action] = true
	}
	if c, _, _, err := r.calibrationCandidate(t.Context(), 7); err != nil || c != nil {
		t.Fatal("automatic calibration", c, err)
	}
	res := httptest.NewRecorder()
	ops := Operations{Registry: r, Store: &laneOpsFixture{}}
	ops.runCalibration(res, httptest.NewRequest("POST", "/", nil), "start_calibration", calibrationInput{Provider: &s.Provider})
	if res.Code != 409 {
		t.Fatalf("manual calibration returned %d", res.Code)
	}
}

func TestFixedCalibrationRequiresOneMatchingMeasuredContext(t *testing.T) {
	var p calibrationProfile
	if err := json.Unmarshal([]byte(`{"residency_source":"calibrated","sleeping_residual_mb":600,"sleep_l1_transient_host_ram_mb":100,
		"min_kv_cache_mb":2048,"max_kv_cache_mb":2048,"calibrated_kv_mb":2048,"fixed_calibration_context":4096,
		"kv_cache_to_max_model_len_pairs":[{"kv_mb":2048,"max_model_len":4096}]}`), &p); err != nil || p.needs(false) {
		t.Fatal("valid fixed measurement rejected", err)
	}
	for name, change := range map[string]func(*calibrationProfile){
		"stale":                    func(p *calibrationProfile) { p.Stale = true },
		"missing sleep":            func(p *calibrationProfile) { p.Transient = nil },
		"ordinary collapsed sweep": func(p *calibrationProfile) { p.FixedContext = 0 },
		"changed context":          func(p *calibrationProfile) { p.FixedContext = 8192 },
		"changed budget":           func(p *calibrationProfile) { p.CalibratedKV = 4096 },
		"no pairs":                 func(p *calibrationProfile) { p.Pairs = nil },
		"two pairs":                func(p *calibrationProfile) { p.Pairs = append(p.Pairs, p.Pairs[0]) },
		"wrong budget": func(p *calibrationProfile) {
			p.Pairs = []json.RawMessage{json.RawMessage(`{"kv_mb":1024,"max_model_len":4096}`)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			other := p
			change(&other)
			if !other.needs(false) {
				t.Fatal("missing or inconsistent evidence accepted")
			}
		})
	}
}
