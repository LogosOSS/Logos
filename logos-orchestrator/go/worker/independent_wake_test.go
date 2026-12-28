package worker

import (
	"context"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func sleepingPair() map[string]any {
	f := coldFixture()
	lanes := []any{}
	profiles := map[string]any{}
	for model, id := range map[string]string{"resident": "1", "org/model": "2"} {
		lanes = append(lanes, map[string]any{"model": model, "lane_id": id, "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": id})
		profiles[model] = map[string]any{"engine": "vllm", "residency_source": "calibrated", "loaded_vram_mb": 20000, "sleeping_residual_mb": 500, "tensor_parallel_size": 1}
	}
	f["lanes"] = lanes
	f["model_profiles"] = profiles
	return f
}

func confirmFirstWake(f map[string]any) {
	for _, row := range f["lanes"].([]any) {
		l := row.(map[string]any)
		if l["lane_id"] == "2" {
			l["runtime_state"] = "loaded"
			l["sleep_state"] = "awake"
		}
	}
	d := f["devices"].(map[string]any)
	d["devices"].([]any)[2].(map[string]any)["memory_free_mb"] = 4500
	d["free_memory_mb"] = 36500
}

// A queued wake takes precedence. Once its lane is serving, a short-lived
// demand signal on an independent GPU must not wait for the next timer tick.
func TestQueuedWakeFollowedByIndependentDemand(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.planner.mode = "demand"
	r.planner.cycle = 10 * time.Second
	r.demand = map[string]*modelDemand{"resident": {score: .58, updated: time.Now()}}
	r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return true, nil })
	f := sleepingPair()
	ctx, peer := coldPeerWithStatus(t, r, f, "org/model", "resident")
	lease := make(chan *WarmLease, 1)
	go func() { l, _ := r.AcquireWarm(ctx, []int64{7}, "org/model", 1); lease <- l }()
	accept := func(lane string) {
		t.Helper()
		var cmd struct {
			ID     string `json:"cmd_id"`
			Action string `json:"action"`
			Params struct {
				Lane string `json:"lane_id"`
			} `json:"params"`
		}
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != "wake_lane" || cmd.Params.Lane != lane {
			t.Fatalf("expected wake of lane %s, got %+v: %v", lane, cmd, err)
		}
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": true}); err != nil {
			t.Fatal(err)
		}
	}
	accept("2")
	confirmFirstWake(f)
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": f}); err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-lease:
		if l == nil || l.Lane != "2" {
			t.Fatal("missing queued grant")
		}
		defer l.Release()
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	accept("1")
}

func TestIndependentWakeRechecksBothAllocations(t *testing.T) {
	f := sleepingPair()
	confirmFirstWake(f)
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "lru"
	queue := r.warmQueue
	r.warmQueue = nil
	r.demand = map[string]*modelDemand{"resident": {score: .8, updated: now}}
	p := s.coldPlan("resident")
	if p == nil {
		t.Fatal("missing standby")
	}
	plan := *p
	plan.afterWake = "2"
	s.cold, s.extra = &plan, &plan
	if !r.stillWantsReplica(s, &plan) {
		t.Fatal("independent wake denied")
	}
	r.warmQueue = queue
	if r.stillWantsReplica(s, &plan) {
		t.Fatal("new queued work must take priority")
	}
	r.warmQueue = nil
	plan.action = "add_lane"
	if s.independentWake(plan.afterWake, &plan) {
		t.Fatal("a load cannot follow a queued wake")
	}
	plan.action = "wake_lane"
	if s.independentWake("unknown", &plan) {
		t.Fatal("lost track of the first allocation")
	}
	for _, tc := range []struct {
		first, next string
		want        bool
	}{
		{"2", "1", true}, {"0,2", "1", true}, {"2,1", "1", false}, {"2", "1,2", false}, {"all", "1", false}, {"2", "auto", false}, {"", "1", false}, {"2", "1,1", false},
	} {
		for i, l := range s.residency.rows {
			if l.ID == "2" {
				s.residency.rows[i].Occupied = tc.first
			} else {
				s.residency.rows[i].Occupied = tc.next
			}
		}
		if got := r.stillWantsReplica(s, &plan); got != tc.want {
			t.Errorf("first=%q next=%q: got %t", tc.first, tc.next, got)
		}
	}
}
