package worker

import "testing"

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
