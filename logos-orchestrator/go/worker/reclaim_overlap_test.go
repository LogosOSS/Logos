package worker

import (
	"maps"
	"testing"
	"time"
)

// Both busy lanes are otherwise equal. The older one cannot help wake
// the sleeping model because it occupies a different GPU.
func TestReclaimOnlyDrainsGPUsUsedByWakeTarget(t *testing.T) {
	f := residentFixture()
	f["gpu_devices"] = "0,1"
	devices := f["devices"].(map[string]any)
	gpu := maps.Clone(devices["devices"].([]any)[0].(map[string]any))
	gpu["extra"] = map[string]int{"index": 1}
	devices["devices"] = append(devices["devices"].([]any), gpu)
	devices["free_memory_mb"] = 6000
	first := f["lanes"].([]any)[0].(map[string]any)
	first["active_requests"] = 1
	other := maps.Clone(first)
	other["lane_id"], other["gpu_devices"] = "other", "1"
	target := map[string]any{"lane_id": "target", "model": "org/model", "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": "1"}
	f["lanes"] = []any{first, other, target}
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "lru"
	s.residency.ages["other"].lastUse = now.Add(-time.Minute)
	r.demand = map[string]*modelDemand{"org/model": {score: 8, updated: now}}
	for range 2 {
		r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	}
	if s.coldPlan("org/model") != nil {
		t.Fatal("target already fits")
	}
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.lane != "other" || a.command != "sleep_lane" || a.drainLoadedAt.IsZero() {
		t.Fatalf("expected drain on GPU 1, got %+v", a)
	}

	// Without a sleeping target the cold planner can place it on GPU 0.
	f["lanes"] = []any{first, other}
	s.Runtime = coldRuntime(t, f)
	s.statuses++
	s.warm.observe(s.Runtime)
	s.residency.observe(s, now)
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.lane != "main" {
		t.Fatalf("expected LRU cold placement, got %+v", a)
	}
}

func TestWakeReclaimRequiresCompatiblePlacement(t *testing.T) {
	plan := &coldProposal{action: "wake_lane", lane: "target"}
	steps := []reclaimStep{{action: residencyAction{lane: "other"}, gpus: []int{1}}}
	var state residencyState
	if state.firstReclaim(steps, plan) != nil {
		t.Fatal("missing wake target")
	}
	for _, tc := range []struct {
		gpu        string
		compatible bool
	}{{"0", false}, {"invalid", false}, {"0,1", true}, {"auto", true}} {
		state.rows = []coldLane{{laneTelemetry: laneTelemetry{ID: "target"}, Effective: tc.gpu, GPUs: "1"}}
		if got := state.firstReclaim(steps, plan); (got != nil) != tc.compatible {
			t.Errorf("placement %q: got %+v", tc.gpu, got)
		}
	}
}
