package worker

import "testing"

func replicaReclaimFixture(t *testing.T) map[string]any {
	t.Helper()
	f := residentFixture()
	f["max_lanes"] = 8
	f["startup_gmu_by_model"] = map[string]any{"org/model": map[string]any{"gpu_memory_utilization": .5}}
	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 26000
	gpu := devices["devices"].([]any)[0].(map[string]any)
	gpu["memory_free_mb"], gpu["memory_total_mb"] = 26000, 96000
	sizes := map[string]int{"resident": 20000, "org/model": 52000, "low": 30000}
	for model, mem := range sizes {
		f["model_profiles"].(map[string]any)[model] = map[string]any{
			"loaded_vram_mb": mem, "sleeping_residual_mb": 500,
			"engine": "vllm", "residency_source": "calibrated", "kv_budget_mb": 1024,
		}
	}
	lane := func(id, model string) map[string]any {
		return map[string]any{
			"lane_id": id, "model": model, "gpu_devices": "0", "runtime_state": "loaded",
			"sleep_state": "awake", "sleep_mode_enabled": true, "effective_vram_mb": sizes[model],
		}
	}
	f["lanes"] = []any{lane("main", "resident"), lane("sibling", "resident"), lane("low", "low")}
	return f
}

func TestIdleReclaimReconsidersAllLanesWhenSpareCopyIsTooSmall(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
	t.Setenv("LOGOS_REPLICA_FIRST_EVICTION", "true")
	// One spare copy releases 19,500 MB. The second is the last copy.
	// The lower-demand model alone can cover the entire 26,500 MB deficit.
	f := replicaReclaimFixture(t)
	r, s, now := residentRegistry(t, f)
	s.Capabilities = append(s.Capabilities, "low")
	r.demand = map[string]*modelDemand{
		"resident": {score: 5, updated: now}, "low": {score: .1, updated: now}, "org/model": {score: .7, updated: now},
	}
	if s.coldPlan("org/model") != nil {
		t.Fatal("target already fits")
	}
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.lane != "low" || a.command != "sleep_lane" || a.targetCommand != "add_lane" {
		t.Fatalf("expected the low-demand lane alone to make room, got %+v", a)
	}
}

func TestIdleReclaimFreeLaneSlotOnDifferentGPU(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	f := residentFixture()
	f["max_lanes"] = 1
	f["gpu_devices"] = "0,1"
	f["restore_gpu_pool_by_model"] = map[string][]int{"org/model": {1}}
	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 27000
	devices["devices"] = append(devices["devices"].([]any), map[string]any{"memory_free_mb": 24000, "memory_total_mb": 24000, "extra": map[string]int{"index": 1}})
	r, s, now := residentRegistry(t, f)
	if s.coldPlan("org/model") != nil {
		t.Fatal("load bypassed lane limit")
	}
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.lane != "main" || a.command != "delete_lane" || a.targetCommand != "add_lane" {
		t.Fatalf("missing lane slot on idle GPU: %+v", a)
	}
}

func TestSpareCopiesExcludeLastServingLane(t *testing.T) {
	r, s, _ := residentRegistry(t, residentFixture())
	lane := s.residency.rows[0]
	if spare := r.spareCopies([]victim{{lane: lane}}); len(spare) != 0 {
		t.Fatal("only copy was expendable")
	}
	other := lane
	other.ID = "other"
	s.warm.lanes = append(s.warm.lanes, warmLane{id: "other", model: "resident"})
	victims := []victim{{lane: lane}, {lane: other}}
	if spare := r.spareCopies(victims); len(spare) != 1 || spare[0].lane.ID != "main" {
		t.Fatalf("expected one spare copy: %+v", spare)
	}
	s.residency.draining = true
	s.residency.action = &residencyAction{lane: "other"}
	if spare := r.spareCopies(victims); len(spare) != 0 {
		t.Fatal("a draining peer counted as available")
	}
}

func TestReplicaPreferenceCanBeDisabled(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	for _, flag := range []string{"true", " no ", "0", "FALSE"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv("LOGOS_REPLICA_FIRST_EVICTION", flag)
			f := replicaReclaimFixture(t)
			// One spare now suffices. Both choices are below the load floor.
			f["model_profiles"].(map[string]any)["org/model"].(map[string]any)["loaded_vram_mb"] = 40000
			f["startup_gmu_by_model"] = map[string]any{"org/model": map[string]any{"gpu_memory_utilization": .4}}
			r, s, now := residentRegistry(t, f)
			s.Capabilities = append(s.Capabilities, "low")
			r.demand = map[string]*modelDemand{"resident": {score: .8, updated: now}, "low": {score: .1, updated: now}}
			want := "low"
			if flag == "true" {
				want = "resident"
			}
			a := r.reclaim(s, "org/model", now, false)
			if a == nil || a.model != want || a.command != "sleep_lane" {
				t.Fatalf("expected %s, got %+v", want, a)
			}
		})
	}
}
