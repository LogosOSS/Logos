package worker

import "testing"

func TestRustWakeUsesCurrentCalibration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		stale      bool
		withPython bool
		wantLane   string
	}{
		{"current Rust measurement", false, false, "rust"},
		{"stale measurement", true, false, ""},
		{"ordinary replica remains available", true, true, "python"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := coldFixture()
			const model = "org/model"
			profile := runtime["model_profiles"].(map[string]any)[model].(map[string]any)
			profile["calibration_stale"] = tc.stale
			lane := func(id string) map[string]any {
				return map[string]any{"lane_id": id, "model": model, "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": "1,2"}
			}
			rust := lane("rust")
			rust["lane_config"] = map[string]any{"vllm_config": map[string]any{"env_overrides": map[string]string{"VLLM_USE_RUST_FRONTEND": "1"}}}
			rows := []any{rust}
			if tc.withPython {
				rows = append(rows, lane("python"))
			}
			runtime["lanes"] = rows
			s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{model}, Runtime: coldRuntime(t, runtime)}}
			p := planCold(s, model)
			if tc.wantLane == "" {
				if p != nil {
					t.Fatalf("unexpected wake: %+v", p)
				}
			} else if p == nil || p.action != "wake_lane" || p.lane != tc.wantLane {
				t.Fatalf("want wake of %q, got %+v", tc.wantLane, p)
			}
		})
	}
}

func TestWakeReservesHeadroomOnEveryOccupiedGPU(t *testing.T) {
	// Waking restores the missing portion of a 16,000 MB allocation.
	// Each participating GPU also needs 500 MB of runtime headroom.
	for _, tc := range []struct {
		name, devices              string
		tp, residual, free0, free1 int
		want                       bool
	}{
		{"single device at margin", "0", 1, 1000, 15500, 0, true},
		{"unrelated GPU cannot cover missing margin", "0", 1, 1000, 15499, 24000, false},
		{"two ranks share the residual", "0,1", 2, 1000, 8000, 8000, true},
		{"first rank short", "0,1", 2, 1000, 7999, 20000, false},
		{"second rank short", "0,1", 2, 1000, 20000, 7999, false},
		{"no residual at margin", "0,1", 2, 0, 8500, 8500, true},
		{"all devices still need a margin", "all", 2, 0, 8499, 20000, false},
		{"full residual still needs runtime headroom", "0", 1, 16000, 499, 24000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := coldFixture()
			profile := runtime["model_profiles"].(map[string]any)["org/model"].(map[string]any)
			profile["loaded_vram_mb"] = 16000
			profile["sleeping_residual_mb"] = tc.residual
			profile["tensor_parallel_size"] = tc.tp
			devices := runtime["devices"].(map[string]any)
			cards := devices["devices"].([]any)[:2]
			cards[0].(map[string]any)["memory_free_mb"] = tc.free0
			cards[1].(map[string]any)["memory_free_mb"] = tc.free1
			devices["devices"] = cards
			devices["free_memory_mb"] = tc.free0 + tc.free1
			runtime["lanes"] = []any{map[string]any{
				"model": "org/model", "lane_id": "standby", "runtime_state": "sleeping",
				"sleep_state": "sleeping", "occupied_gpu_devices": tc.devices,
			}}
			s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, runtime)}}
			p := planCold(s, "org/model")
			if !tc.want && p != nil {
				t.Fatalf("unsafe wake admitted with %d and %d MB free: %+v", tc.free0, tc.free1, p)
			}
			if tc.want && (p == nil || p.action != "wake_lane" || p.lane != "standby") {
				t.Fatalf("expected wake at exact headroom, got %+v", p)
			}
		})
	}
}
