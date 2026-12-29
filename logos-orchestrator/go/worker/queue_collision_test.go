package worker

import (
	"context"
	"testing"
)

func TestSharedQueueSkipsOccupiedPlannerIDs(t *testing.T) {
	f := coldFixture()
	f["lanes"] = []any{map[string]any{"model": "org:model", "lane_id": "planner-org_model", "runtime_state": "loaded", "gpu_devices": "0"}}
	for _, replica := range []bool{false, true} {
		r, s, _ := residentRegistry(t, f)
		got := planPlacement(s, "org/model", replica)
		if got == nil || got.lane != "planner-org_model-2" || got.params["lane_id"] != got.lane || got.params["model"] != "org/model" {
			t.Errorf("replica=%v, unexpected proposal %+v", replica, got)
		}
		selected, proposal := r.coldCandidateLocked("org/model", []int64{7}, nil)
		if proposal == nil || selected != s || proposal.lane != "planner-org_model-2" {
			t.Errorf("queued first copy blocked by another model")
		}
	}
}

func TestReclaimChecksActualTargetBeforeChangingVictim(t *testing.T) {
	f := residentFixture()
	f["gpu_devices"] = "0,1"
	devices := f["devices"].(map[string]any)
	devices["devices"] = append(devices["devices"].([]any), map[string]any{
		"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 0, "extra": map[string]int{"index": 1},
	})
	const existing, target = "planner-org_model", "planner-org_model-2"
	f["lanes"] = append(f["lanes"].([]any), map[string]any{
		"model": "org:model", "lane_id": existing, "runtime_state": "loaded", "gpu_devices": "1", "is_static": true,
	})
	r, s, now := residentRegistry(t, f)
	s.actions["apply_lanes"] = true
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.lane != "main" || a.command != "sleep_lane" {
		t.Fatalf("no feasible sleep before load: %+v", a)
	}
	for _, replace := range []bool{false, true} {
		r.coldApply = replace
		for _, locked := range []string{existing, target} {
			r.ColdGuards = coldGuardsFunc(func(_ context.Context, _ int64, model, lane string, wholeSet bool) (bool, error) {
				if model == "org/model" && (lane != target || wholeSet != replace) {
					t.Errorf("guarded %q, replace=%v, expected %q, replace=%v", lane, wholeSet, target, replace)
				}
				return lane != locked, nil
			})
			if got := r.allowedResidency(t.Context(), s, a); got != (locked != target) {
				t.Errorf("lock on %q, unexpected approval %v", locked, got)
			}
		}
	}
	// The guarded command must expire if a new status changes the target ID.
	f["lanes"] = f["lanes"].([]any)[:1]
	s.Runtime = coldRuntime(t, f)
	s.residency.observe(s, now)
	if current := r.reclaim(s, "org/model", now, false); current == nil || *current == *a {
		t.Fatalf("changed placement did not invalidate the original decision: %+v", current)
	}
}
