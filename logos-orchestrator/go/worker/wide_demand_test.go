package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The destination has room for a second serving copy on GPU 1. A wider
// model can use both GPUs once the idle resident on GPU 0 goes to sleep.
func wideDemandPeers(t *testing.T) (*Registry, *session, *WarmLease, *warmWaiter) {
	t.Helper()
	f := residentFixture()
	f["gpu_devices"] = "all"
	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 27000
	devices["devices"] = append(devices["devices"].([]any), map[string]any{
		"memory_total_mb": 24000, "memory_free_mb": 24000, "extra": map[string]int{"index": 1},
	})
	profiles := f["model_profiles"].(map[string]any)
	profiles["org/model"].(map[string]any)["tensor_parallel_size"] = 1
	profiles["wide"] = coldFixture()["model_profiles"].(map[string]any)["org/model"]
	f["startup_gmu_by_model"].(map[string]any)["wide"] = map[string]any{"gpu_memory_utilization": .75}
	r, peer, dst, now := queuedPeers(t, "demand", busyPeer(), f)
	r.planner.dedup, r.planner.replicate, r.coldApply = true, true, false
	dst.Capabilities = append(dst.Capabilities, "wide")
	peer.warm.lanes[0].waiting = 0
	lease := r.acquireWarmLocked([]int64{peer.Provider}, "org/model", 1, 0, nil)
	if lease == nil {
		t.Fatal("expected a serving peer")
	}
	peer.warm.lanes[0].waiting = 2
	peer.warm.started[lease.Lane][lease] = now.Add(-10 * r.planner.cycle)
	w := &warmWaiter{ctx: t.Context(), providers: []int64{peer.Provider, dst.Provider}, arrived: now, tokens: 100}
	r.enqueueWarm(lease.model, w)
	return r, dst, lease, w
}

func TestWideDemandProtectsOnlyEligibleDestinations(t *testing.T) {
	for _, scenario := range []string{"recent", "only source", "warmup", "latent", "expired", "released", "short window", "deadline", "dedup off"} {
		t.Run(scenario, func(t *testing.T) {
			r, dst, lease, w := wideDemandPeers(t)
			switch scenario {
			case "warmup":
				r.Announce("wide", []int64{dst.Provider})
			case "latent":
				r.RecordDemand("wide", true)
			default:
				r.RecordDemand("wide", false)
			}
			switch scenario {
			case "only source":
				peer := lease.session
				peer.Capabilities = append(peer.Capabilities, "wide")
				peer.residency.profiles["wide"] = dst.residency.profiles["wide"]
				peer.residency.profiles[lease.model] = dst.residency.profiles[lease.model]
				delete(dst.residency.profiles, "wide")
			case "expired":
				r.demand["wide"].recent[0] = w.arrived.Add(-time.Hour)
			case "released":
				lease.Release()
			case "short window":
				lease.session.warm.lanes[0].window = w.tokens - 1
			case "deadline":
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				w.ctx = ctx
			case "dedup off":
				r.planner.dedup = false
			}
			want := scenario != "recent"
			chosen, _ := r.queuedColdCandidate(lease.model, w)
			reclaim := r.needsReclaim(dst, lease.model, w, time.Now())
			if (chosen == dst) != want || reclaim != want {
				t.Fatalf("direct=%t reclaim=%t, want both %t", chosen == dst, reclaim, want)
			}
		})
	}
}

func TestWideDemandStopsDeferringAfterOriginalWaitBudget(t *testing.T) {
	r, dst, lease, w := wideDemandPeers(t)
	r.RecordDemand("wide", false)
	w.arrived = time.Now().Add(-8 * r.planner.cycle)
	if chosen, _ := r.queuedColdCandidate(lease.model, w); chosen != dst {
		t.Fatal("lease age during the wait extended the original budget")
	}
}

func TestWideDemandRechecksCanceledPinnedStart(t *testing.T) {
	r, dst, lease, _ := wideDemandPeers(t)
	r.RecordDemand("wide", false)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pin := &warmWaiter{ctx: ctx, providers: []int64{dst.Provider}, arrived: time.Now()}
	r.enqueueWarm(lease.model, pin)
	chosen, plan := r.queuedColdCandidate(lease.model, pin)
	if chosen != dst || plan == nil {
		t.Fatal("pinned waiter did not get its own placement")
	}
	dst.cold = plan
	if !r.stillNeedsCold(dst, plan) {
		t.Fatal("live pinned waiter lost its reservation")
	}
	cancel()
	if r.stillNeedsCold(dst, plan) {
		t.Fatal("deferred waiter inherited the canceled request's reservation")
	}
}

func TestWideDemandDoesNotHideAnotherQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, dst, lease, _ := wideDemandPeers(t)
		dst.life = t.Context()
		r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) { return false, nil })
		for range 3 {
			r.RecordDemand(lease.model, false)
		}
		r.RecordDemand("wide", false)
		r.enqueueWarm("wide", &warmWaiter{ctx: t.Context(), providers: []int64{dst.Provider}, arrived: time.Now()})
		r.mu.Lock()
		r.residencyCycle(dst, time.Now())
		action := dst.residency.action
		r.mu.Unlock()
		synctest.Wait()
		if action == nil || action.target != "wide" || action.command != "sleep_lane" {
			t.Fatalf("missing reclaim for wider model: %+v", action)
		}
	})
}

func TestWideDemandAlsoDefersSpeculativeReplica(t *testing.T) {
	r, dst, lease, _ := wideDemandPeers(t)
	r.warmQueue = nil
	for range 3 {
		r.RecordDemand(lease.model, false)
	}
	if r.replicaPlan(dst, lease.model, time.Now()) == nil {
		t.Fatal("expected an eligible speculative replica")
	}
	r.RecordDemand("wide", false)
	if r.replicaPlan(dst, lease.model, time.Now()) != nil {
		t.Fatal("speculation consumed capacity protected for a wider model")
	}
	lease.Release()
	if r.replicaPlan(dst, lease.model, time.Now()) == nil {
		t.Fatal("reservation outlived its long booking")
	}
}

func TestLocalStandbyProtectsRecentWideDemand(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		running, waiting, booked int
		wantWake                 bool
	}{
		{"idle", 0, 0, 0, false},
		{"one stream", 1, 0, 1, false},
		{"below threshold", 2, 1, 3, false},
		{"concurrent streams", 4, 0, 0, true},
		{"engine backlog", 3, 1, 0, true},
		{"unreported bookings", 0, 0, 4, true},
		{"queued", 0, 0, 0, true},
		{"only sleeping", 0, 0, 0, true},
		{"expired", 0, 0, 0, true},
		{"dedup off", 0, 0, 0, true},
		{"uncalibrated", 0, 0, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := simpleFixture()
			profiles := f["model_profiles"].(map[string]any)
			profiles["resident"].(map[string]any)["tensor_parallel_size"] = 1
			profiles["org/model"].(map[string]any)["tensor_parallel_size"] = 2
			if tc.name == "uncalibrated" {
				delete(profiles["org/model"].(map[string]any), "residency_source")
			}
			rows := []any{map[string]any{"lane_id": "standby", "model": "resident", "sleep_state": "sleeping", "runtime_state": "loaded", "gpu_devices": "1"}}
			if tc.name != "only sleeping" {
				main := f["lanes"].([]any)[0].(map[string]any)
				main["backend_metrics"] = map[string]int{"requests_running": tc.running, "queue_waiting": tc.waiting}
				rows = append(rows, main)
			}
			f["lanes"] = rows
			r, s, now := residentRegistry(t, f)
			r.planner.mode, r.planner.dedup = "demand", tc.name != "dedup off"
			s.warm.active = map[string]int{"main": tc.booked}
			r.warmQueue = nil
			if tc.name == "queued" {
				r.warmQueue = map[string][]*warmWaiter{"resident": {{ctx: t.Context(), providers: []int64{s.Provider}, arrived: now}}}
			}
			recent := now
			if tc.name == "expired" {
				recent = recent.Add(-time.Hour)
			}
			r.demand = map[string]*modelDemand{
				"resident":  {score: .7, updated: now},
				"org/model": {recent: []time.Time{recent}, updated: recent},
			}
			plan := r.replicaPlan(s, "resident", now)
			if (plan != nil) != tc.wantWake || plan != nil && (plan.action != "wake_lane" || plan.lane != "standby") {
				t.Fatalf("want standby wake=%t, got %+v", tc.wantWake, plan)
			}
		})
	}
}
