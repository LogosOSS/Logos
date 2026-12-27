package worker

import (
	"encoding/json"
	"testing"
)

func coldRuntime(t *testing.T, data map[string]any) map[string]json.RawMessage {
	t.Helper()
	contents, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	var runtime map[string]json.RawMessage
	if err = json.Unmarshal(contents, &runtime); err != nil {
		t.Fatal(err)
	}
	return runtime
}

func coldFixture() map[string]any {
	device := func(id int, free int) map[string]any {
		return map[string]any{"health": "ok", "kind": "nvidia", "memory_free_mb": free, "memory_total_mb": 24000, "extra": map[string]int{"index": id}}
	}
	return map[string]any{
		"devices":     map[string]any{"mode": "nvidia", "telemetry_available": true, "devices": []any{device(0, 10000), device(1, 22000), device(2, 24000)}, "free_memory_mb": 56000},
		"host_memory": map[string]any{"source": "proc-meminfo", "available_mb": 65000},
		"max_lanes":   3, "lanes": []any{},
		"model_profiles":       map[string]any{"org/model": map[string]any{"engine": "vllm", "residency_source": "calibrated", "base_residency_mb": 32000, "loaded_vram_mb": 31000, "tensor_parallel_size": 2, "host_ram_mb": 2048, "kv_budget_mb": 1024, "kv_cache_to_max_model_len_pairs": []any{map[string]int{"kv_mb": 1024, "max_model_len": 8192}}}},
		"startup_gmu_by_model": map[string]any{"org/model": map[string]any{"gpu_memory_utilization": 0.72}},
	}
}

func TestColdPlacementMatchesCalibratedSlice(t *testing.T) {
	fixture := coldFixture()
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, fixture)}}
	planned := planCold(s, "org/model")
	if planned == nil || planned.action != "add_lane" || planned.lane != "planner-org_model" || planned.params["gpu_devices"] != "1,2" {
		t.Fatalf("unexpected placement %#v", planned)
	}
	config := planned.params["vllm_config"].(map[string]any)
	if config["tensor_parallel_size"] != 2 || config["max_model_len"] != 8192 || config["enable_sleep_mode"] != true {
		t.Fatalf("wrong measured configuration: %#v", config)
	}
}

func TestColdPlacementRejectsUnsafeResources(t *testing.T) {
	for name, change := range map[string]func(map[string]any){
		"missing calibration": func(m map[string]any) { delete(m, "model_profiles") },
		"uncalibrated": func(m map[string]any) {
			m["model_profiles"].(map[string]any)["org/model"].(map[string]any)["residency_source"] = "estimated"
		},
		"host headroom": func(m map[string]any) {
			m["host_memory"] = map[string]any{"source": "proc-meminfo", "available_mb": 4500}
		},
		"unavailable device": func(m map[string]any) {
			m["devices"].(map[string]any)["devices"].([]any)[2].(map[string]any)["health"] = "error"
		},
		"configured subset": func(m map[string]any) { m["gpu_devices"] = "0,2" },
		"transfer":          func(m map[string]any) { m["lane_transfers"] = []any{map[string]any{"operation": "unloading"}} },
		"worker fault":      func(m map[string]any) { m["node_health"] = map[string]any{"healthy": false} },
		"failed previous load": func(m map[string]any) {
			m["lanes"] = []any{map[string]any{"model": "org/model", "lane_id": "first", "runtime_state": "error"}}
		},
		"other resident": func(m map[string]any) {
			m["lanes"] = []any{map[string]any{"model": "another-model", "lane_id": "other", "runtime_state": "loaded"}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := coldFixture()
			change(m)
			s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, m)}}
			if op := planCold(s, "org/model"); op != nil {
				t.Fatalf("unsafe proposal %#v", op)
			}
		})
	}
}

func TestColdWakeUsesSleepingLanesActualDevices(t *testing.T) {
	m := coldFixture()
	m["lanes"] = []any{map[string]any{"model": "org/model", "lane_id": "existing", "runtime_state": "sleeping", "sleep_state": "sleeping", "effective_gpu_devices": "all", "occupied_gpu_devices": "1,2"}}
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, m)}}
	got := planCold(s, "org/model")
	if got == nil || got.action != "wake_lane" || got.lane != "existing" || len(got.params) != 1 {
		t.Fatalf("unexpected wake %#v", got)
	}
	m["devices"].(map[string]any)["devices"].([]any)[1].(map[string]any)["memory_free_mb"] = 8500
	s.Runtime = coldRuntime(t, m)
	if planCold(s, "org/model") != nil {
		t.Fatal("woke lane on an occupied card")
	}
}

func TestConfiguredKVAndCalibratedPlacementCannotExceedMemory(t *testing.T) {
	m := coldFixture()
	m["configured_vllm_by_model"] = map[string]any{"org/model": map[string]any{"kv_cache_memory_bytes": "16G"}}
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, m)}}
	if planCold(s, "org/model") != nil {
		t.Fatal("issued a load whose configured KV pin exceeds available headroom")
	}
	p := coldProfile{Pairs: []coldKV{{MB: 2048, Context: 4000, Parallel: 3}, {MB: 1024, Context: 4000, Parallel: 1}, {MB: 1536, Context: 4000, Parallel: 2}, {MB: 4096, Context: 8000}}}
	kv, ok := p.kvConfig(2100, 0)
	if !ok || kv["max_model_len"] != 4000 || kv["kv_cache_memory_bytes"] != "1536M" {
		t.Fatal(kv, ok)
	}
	kv, ok = p.kvConfig(10000, 2500)
	if !ok || kv["max_model_len"] != 4000 || kv["kv_cache_memory_bytes"] != "2500M" {
		t.Fatal("the configured allocation must use a context measured within its budget", kv, ok)
	}
	p.ContextFloor = 1
	if _, ok := p.kvConfig(10000, 2500); ok {
		t.Fatal("the pin cannot supply the calibrated minimum context")
	}
}

func TestColdPlacementRespectsObservedFootprintAndOperatorKV(t *testing.T) {
	m := coldFixture()
	profile := m["model_profiles"].(map[string]any)["org/model"].(map[string]any)
	profile["base_residency_mb"] = 41123
	profile["loaded_vram_mb"] = 23034
	profile["tensor_parallel_size"] = 1
	profile["kv_budget_mb"] = 30720
	profile["kv_cache_to_max_model_len_pairs"] = []any{map[string]int{"kv_cache_mb": 30720, "max_model_len": 131072}}
	gpu := m["devices"].(map[string]any)["devices"].([]any)[0].(map[string]any)
	gpu["memory_total_mb"] = 46068
	gpu["memory_free_mb"] = 46068
	m["configured_vllm_by_model"] = map[string]any{"org/model": map[string]any{"tensor_parallel_size": 1, "kv_cache_memory_bytes": "13958643712"}}
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, m)}}
	p := planCold(s, "org/model")
	if p == nil {
		t.Fatal("a calibration reservation prevented a proven fitting placement")
	}
	if v := p.params["vllm_config"].(map[string]any)["kv_cache_memory_bytes"]; v != "13G" {
		t.Fatalf("planned KV cache %v, want the 13 GiB configured on the node", v)
	}
}

func TestColdRustLoadAndReclaimRequireFreshCalibration(t *testing.T) {
	const model = "org/model"
	for _, tc := range []struct {
		name     string
		server   string
		stale    bool
		wantLoad bool
	}{
		{"stale Rust", "rust", true, false},
		{"remeasured Rust", "rust", false, true},
		{"ordinary Python", "python", true, true},
		{"existing profile", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configure := func(f map[string]any) {
				profile := f["model_profiles"].(map[string]any)[model].(map[string]any)
				profile["calibration_stale"] = tc.stale
				if tc.server != "" {
					profile["vllm_api_server"] = tc.server
				}
			}
			free := coldFixture()
			configure(free)
			s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{model}, Runtime: coldRuntime(t, free)}}
			load := planCold(s, model)
			if (load != nil) != tc.wantLoad || (load != nil && load.action != "add_lane") {
				t.Errorf("cold placement: %+v", load)
			}
			r, restoreSession, _ := residentRegistry(t, free)
			saved := &restoreWork{id: "saved", model: model, command: "add_lane"}
			if got := r.canRestore(restoreSession, saved, &residencyAction{}); got != tc.wantLoad {
				t.Errorf("restore of an absent lane: allowed=%v", got)
			}
			crowded := residentFixture()
			configure(crowded)
			r, s, now := residentRegistry(t, crowded)
			action := r.reclaim(s, model, now, false)
			if (action != nil) != tc.wantLoad || (action != nil && (action.command != "sleep_lane" || action.targetCommand != "add_lane")) {
				t.Errorf("reclaim of an existing lane: %+v", action)
			}
		})
	}
}

func TestStaleServerDecisionFollowsTheRequestedLayout(t *testing.T) {
	profile := coldProfile{TP: 2, Stale: true, APIServer: "rust", CalibrationsByTP: []hostCalibration{
		{TP: 1, APIServer: "rust"}, {TP: 2, APIServer: "python"},
	}}
	if profile.staleRust(0) || profile.staleRust(2) || profile.staleRust(4) || !profile.staleRust(1) {
		t.Fatal("configured and restored layouts must use their own HTTP server measurements")
	}
}
