package worker

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"
)

func idleReclaimFixture(t *testing.T, wake bool, residentScore, targetScore float64, queue int) (*Registry, *session, time.Time) {
	t.Helper()
	f := residentFixture()
	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 26000
	gpu := devices["devices"].([]any)[0].(map[string]any)
	gpu["memory_free_mb"], gpu["memory_total_mb"] = 26000, 96000
	// Keep enough host RAM for the larger resident to sleep in these demand tests.
	f["host_memory"].(map[string]any)["available_mb"] = 96000
	for model, mem := range map[string]int{"resident": 70000, "org/model": 60000} {
		p := f["model_profiles"].(map[string]any)[model].(map[string]any)
		p["loaded_vram_mb"], p["sleeping_residual_mb"] = mem, 500
	}
	lanes := f["lanes"].([]any)
	lanes[0].(map[string]any)["effective_vram_mb"] = 70000
	if wake {
		f["lanes"] = append(lanes, map[string]any{"lane_id": "target", "model": "org/model", "runtime_state": "sleeping", "sleep_state": "sleeping", "effective_vram_mb": 500, "occupied_gpu_devices": "0"})
	}
	r, s, now := residentRegistry(t, f)
	r.warmQueue = nil
	r.demand = map[string]*modelDemand{"resident": {score: residentScore, updated: now}, "org/model": {score: targetScore, updated: now}}
	for range queue {
		r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}, arrived: now})
	}
	if s.coldPlan("org/model") != nil {
		t.Fatal("target already fits")
	}
	return r, s, now
}

func TestIdleReclaimProtectsHotResident(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
	for _, score := range []float64{.3, 50} {
		r, s, now := idleReclaimFixture(t, false, score, .02, 1)
		a := r.reclaim(s, "org/model", now, false)
		if score == 50 && a != nil {
			t.Fatalf("evicted hot resident for one waiter: %+v", a)
		}
		if score == .3 && (a == nil || a.command != "sleep_lane" || a.targetCommand != "add_lane") {
			t.Fatalf("expected sleep then load after cooling, got %+v", a)
		}
	}
}

func TestIdleReclaimDemandBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		wake                 bool
		resident, target     float64
		queued, victimQueued int
		allow                bool
	}{
		{"load after burst", false, .3, .02, 8, 0, true},
		{"wake single", true, .3, .02, 1, 0, true},
		{"load below floor", false, .99, 0, 1, 0, true},
		{"load at floor", false, 1, 0, 1, 0, false},
		{"load tie", false, 1, 1.5, 1, 0, false},
		{"load wins", false, 1, 1.51, 1, 0, true},
		{"wake below floor", true, .49, .02, 1, 0, true},
		{"wake tie", true, .5, .25, 1, 0, false},
		{"wake wins", true, .5, .26, 1, 0, true},
		{"wake hot", true, 50, .02, 1, 0, false},
		{"queue enough", false, 1, .02, 4, 0, true},
		{"queue too short", false, 1, .02, 3, 0, false},
		{"victim queue reaches floor", false, .5, .02, 1, 1, false},
		{"target beats waiting victim", false, .5, 2, 1, 1, true},
		{"victim queue below floor", false, .1, .02, 1, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
			t.Setenv("LOGOS_EVICTION_GATE_V2", "yes")
			t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
			t.Setenv("LOGOS_WAKE_COMPETITIVE_RATIO", "1.5")
			r, s, now := idleReclaimFixture(t, tc.wake, tc.resident, tc.target, tc.queued)
			for range tc.victimQueued {
				r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
			}
			a := r.reclaim(s, "org/model", now, false)
			if (a != nil) != tc.allow {
				t.Fatalf("got %+v, want eviction %t", a, tc.allow)
			}
			if a != nil {
				want := "add_lane"
				if tc.wake {
					want = "wake_lane"
				}
				if a.command != "sleep_lane" || a.lane != "main" || a.level != 1 || a.targetCommand != want {
					t.Fatalf("wrong plan: %+v", a)
				}
				s.residency.action = a
				if !r.needResidency(s, a) {
					t.Fatal("valid proposal lost at final check")
				}
			}
		})
	}
}

func TestIdleReclaimPolicySnapshot(t *testing.T) {
	for _, tc := range []struct {
		mode, gate, load, wake string
		forLoad, forWake       bool
	}{
		{"demand", " 1 ", " 2 ", "1.5", false, false},
		{"demand", " TrUE ", ".5", "2", true, false},
		{"demand", "YES", "bad", "0", false, true},
		{"demand", "true", "NaN", "+Inf", false, false},
		{"demand", "false", "2", "1.5", true, true},
		{"demand", "0", "2", "1.5", true, true},
		{"simple", "true", "2", "1.5", true, true},
		{"lru", "true", "2", "1.5", true, true},
	} {
		for _, wake := range []bool{false, true} {
			t.Setenv("LOGOS_RESIDENCY_POLICY", tc.mode)
			t.Setenv("LOGOS_EVICTION_GATE_V2", tc.gate)
			t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", tc.load)
			t.Setenv("LOGOS_WAKE_COMPETITIVE_RATIO", tc.wake)
			r, s, now := idleReclaimFixture(t, wake, 1, .02, 1)
			t.Setenv("LOGOS_EVICTION_GATE_V2", "no")
			t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "0")
			want := tc.forLoad
			if wake {
				want = tc.forWake
			}
			if a := r.reclaim(s, "org/model", now, false); (a != nil) != want {
				t.Errorf("%+v wake=%v got %+v", tc, wake, a)
			}
		}
	}
}

func TestIdleReclaimSingleLocalWaiterWithoutDemand(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	r, s, now := idleReclaimFixture(t, true, .3, 0, 0)
	delete(r.demand, "org/model")
	if a := r.reclaim(s, "org/model", now, false); a != nil {
		t.Fatalf("reclaim without a waiter: %+v", a)
	}
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{8}, arrived: now})
	if a := r.reclaim(s, "org/model", now, false); a != nil {
		t.Fatalf("reclaim for another provider: %+v", a)
	}
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}, arrived: now})
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.command != "sleep_lane" || a.targetCommand != "wake_lane" || a.targetLane != "target" {
		t.Fatalf("missing wake for local waiter: %+v", a)
	}
}

func TestIdleReclaimVictimSum(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
	f := residentFixture()
	// Both 39,500 MiB offloads must fit before comparing their combined demand.
	f["host_memory"].(map[string]any)["available_mb"] = 96000
	f["gpu_devices"] = "0,1"
	devices := f["devices"].(map[string]any)
	devices["free_memory_mb"] = 11000
	var gpus, lanes []any
	profiles := f["model_profiles"].(map[string]any)
	for id, name := range []string{"left", "right"} {
		gpus = append(gpus, map[string]any{"memory_total_mb": 48000, "memory_free_mb": 5500, "extra": map[string]int{"index": id}})
		lanes = append(lanes, map[string]any{"lane_id": name, "model": name, "runtime_state": "loaded", "sleep_state": "awake", "sleep_mode_enabled": true, "effective_vram_mb": 40000, "gpu_devices": strconv.Itoa(id)})
		profiles[name] = map[string]any{"engine": "vllm", "sleeping_residual_mb": 500}
	}
	devices["devices"], f["lanes"] = gpus, lanes
	target := profiles["org/model"].(map[string]any)
	target["loaded_vram_mb"], target["tensor_parallel_size"] = 80000, 2
	r, s, now := residentRegistry(t, f)
	for _, tc := range []struct {
		left, right, target float64
		want                bool
	}{
		{1, 1, 3.5, false}, {1, 1, 3.51, true}, {.6, .6, 0, true}, {1, .5, 2.5, false}, {1, .5, 2.51, true},
	} {
		r.demand = map[string]*modelDemand{"left": {score: tc.left, updated: now}, "right": {score: tc.right, updated: now}, "org/model": {score: tc.target, updated: now}}
		if a := r.reclaim(s, "org/model", now, false); (a != nil) != tc.want {
			t.Errorf("%+v got %+v", tc, a)
		}
	}
	// Device 0 has space for its shard even with the resident still awake.
	// Only the lane on device 1 participates in the competition.
	gpus[0].(map[string]any)["memory_free_mb"] = 43400
	devices["free_memory_mb"] = 48900
	lanes[0].(map[string]any)["effective_vram_mb"] = 4500
	s.Runtime = coldRuntime(t, f)
	s.residency.observe(s, now)
	r.demand = map[string]*modelDemand{"left": {score: 1, updated: now}, "right": {score: 1.2, updated: now}, "org/model": {score: 2.5, updated: now}}
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.lane != "right" {
		t.Fatalf("charged both devices when only one needed room: %+v", a)
	}
}

func TestIdleReclaimPreservesCommittedDrain(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	r, s, now := idleReclaimFixture(t, false, 50, 5, 2)
	s.warm.active["main"] = 1
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.drainLoadedAt.IsZero() {
		t.Fatal("missing busy drain")
	}
	s.residency.action, s.residency.draining = a, true
	delete(s.warm.active, "main")
	r.warmQueue["org/model"] = r.warmQueue["org/model"][:1]
	r.demand["org/model"].score = 0
	if current := r.reclaim(s, "org/model", now, false); current == nil || *current != *a {
		t.Fatal("canceled committed drain")
	}
	delete(r.warmQueue, "org/model")
	if r.reclaim(s, "org/model", now, false) != nil || r.needResidency(s, a) {
		t.Fatal("drain survived its last waiter")
	}
}

func TestIdleReclaimRechecksLiveVictimQueue(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_LOAD_COMPETITIVE_RATIO", "2")
	r, s, now := idleReclaimFixture(t, false, .5, .02, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{8}})
	planned := r.reclaim(s, "org/model", now, false)
	if planned == nil {
		t.Fatal("unrelated waiter blocked local work")
	}
	s.residency.action = planned
	r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{7}})
	if r.needResidency(s, planned) {
		t.Fatal("stale proposal survived new demand")
	}
	r.demand["org/model"].score = 10
	if !r.needResidency(s, planned) {
		t.Fatal("sufficient queue pressure did not permit sleep")
	}
	s.residency.rows[0].SleepEnabled = false
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("queue exception allowed destructive stop")
	}
	cancel()
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.command != "delete_lane" {
		t.Fatal("canceled queue entry blocked stop")
	}
}

func TestIdleReclaimScopeAndDecay(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_WAKE_COMPETITIVE_RATIO", "1.5")
	r, s, now := idleReclaimFixture(t, true, .6, 0, 1)
	if r.reclaim(s, "org/model", now, true) == nil {
		t.Fatal("admission estimate lost capacity")
	}
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("warm incumbent yielded too soon")
	}
	if a := r.reclaim(s, "org/model", now.Add(r.planner.cycle), false); a == nil || a.targetCommand != "wake_lane" {
		t.Fatal("resident did not cool below the floor")
	}
	steps := []reclaimStep{
		{action: residencyAction{model: "other", lane: "disjoint"}, gpus: []int{1}, score: 30},
		{action: residencyAction{model: "resident", lane: "main"}, gpus: []int{0}, score: .4},
	}
	p := &coldProposal{action: "wake_lane", lane: "target", model: "org/model"}
	if a := r.selectReclaim(s, steps, p, placementFor(s, p.model), now, false); a == nil || a.lane != "main" {
		t.Fatal("charged a disjoint GPU")
	}
}

func TestIdleReclaimLegacyLoad(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "false")
	r, s, now := idleReclaimFixture(t, false, .3, .02, 1)
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.command != "sleep_lane" || a.targetCommand != "add_lane" {
		t.Fatalf("legacy load blocked: %+v", a)
	}
}

func TestIdleStopPreservesNeededCopies(t *testing.T) {
	for _, mode := range []string{"simple", "lru", "demand"} {
		for _, gate := range []string{"true", "false"} {
			t.Run(mode+"-"+gate, func(t *testing.T) {
				t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
				t.Setenv("LOGOS_EVICTION_GATE_V2", gate)
				for _, sleeping := range []bool{false, true} {
					for _, score := range []float64{.3, 1} {
						r, s, now := idleReclaimFixture(t, false, score, 10, 1)
						l := &s.residency.rows[0]
						l.SleepEnabled = false
						if sleeping {
							l.State, l.Sleep = "sleeping", "sleeping"
						}
						a := r.reclaim(s, "org/model", now, false)
						if score >= 1 && mode != "simple" {
							if a != nil {
								t.Errorf("deleted hot resident, sleeping=%v: %+v", sleeping, a)
							}
						} else if a == nil || a.command != "delete_lane" {
							t.Errorf("missing idle stop, sleeping=%v, score=%v: %+v", sleeping, score, a)
						}
						r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
						if a := r.reclaim(s, "org/model", now, false); a != nil {
							t.Errorf("removed copy with a live waiter: %+v", a)
						}
					}
				}
			})
		}
	}
}

func TestIdleReclaimRechecksSiblingPressure(t *testing.T) {
	for _, mode := range []string{"simple", "lru", "demand"} {
		for _, gate := range []string{"false", "true"} {
			t.Run(mode+"-"+gate, func(t *testing.T) {
				t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
				t.Setenv("LOGOS_EVICTION_GATE_V2", gate)
				r, s, now := idleReclaimFixture(t, false, .1, .02, 1)
				other := s.residency.rows[0]
				other.ID = "other"
				other.Active = []byte("1")
				s.residency.rows = append(s.residency.rows, other)
				a := r.reclaim(s, "org/model", now, false)
				if gate == "false" && a != nil {
					t.Errorf("ignored active sibling: %+v", a)
				}
				if gate == "true" && (a == nil || a.lane != "main" || a.command != "sleep_lane") {
					t.Errorf("missing reversible sleep: %+v", a)
				}
			})
		}
	}
}

func TestReclaimSkipsLockedVictims(t *testing.T) {
	f := residentFixture()
	f["startup_gmu_by_model"] = map[string]any{"org/model": map[string]any{"gpu_memory_utilization": .4}}
	gpu := f["devices"].(map[string]any)["devices"].([]any)[0].(map[string]any)
	gpu["memory_total_mb"] = 48000
	lanes := f["lanes"].([]any)
	f["lanes"] = append(lanes, map[string]any{"lane_id": "other", "model": "resident", "gpu_devices": "0", "runtime_state": "loaded", "sleep_state": "awake", "sleep_mode_enabled": true, "effective_vram_mb": 20000})
	r, s, now := residentRegistry(t, f)
	s.mergeLock("main", lockRevision{1, true})
	if a := r.reclaim(s, "org/model", now, false); a == nil || a.lane != "other" {
		t.Fatalf("locked lane blocked an unlocked alternative: %+v", a)
	}
	s.mergeLock("*", lockRevision{2, true})
	if a := r.reclaim(s, "org/model", now, false); a != nil {
		t.Errorf("reclaimed on a locked worker: %+v", a)
	}
}

func TestQueuedDemandAllowsSleepUntilTheResidentIsBooked(t *testing.T) {
	for _, mode := range []string{"simple", "lru"} {
		for _, age := range []time.Duration{2 * time.Second, 20 * time.Second} {
			t.Run(mode+"-"+age.String(), func(t *testing.T) {
				t.Setenv("LOGOS_RESIDENCY_POLICY", mode)
				t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
				r, s, now := residentRegistry(t, residentFixture())
				r.warmQueue["org/model"][0].arrived = now.Add(-10 * time.Second)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r.enqueueWarm("resident", &warmWaiter{ctx: ctx, providers: []int64{7}, arrived: now.Add(-age)})
				plan := r.reclaim(s, "org/model", now, false)
				if plan == nil || plan.command != "sleep_lane" || plan.lane != "main" || !plan.drainLoadedAt.IsZero() {
					t.Fatalf("queued work alone blocked reversible sleep: %+v", plan)
				}
				s.residency.action = plan
				if !r.needResidency(s, plan) {
					t.Fatal("valid sleep rejected before dispatch")
				}
				lease := r.acquireWarmLocked([]int64{7}, "resident", 1, 0, nil)
				if lease == nil {
					t.Fatal("cannot simulate admission during asynchronous guard")
				}
				if r.needResidency(s, plan) {
					t.Fatal("booked lane still eligible for sleep")
				}
				cancel()
				if r.needResidency(s, plan) {
					t.Fatal("canceling the waiter lost an active booking")
				}
				lease.Release()
				if !r.needResidency(s, plan) {
					t.Fatal("finished booking blocked the idle lane")
				}
				l := &s.residency.rows[0]
				for _, field := range []*json.RawMessage{&l.Active, &l.Backend.Running, &l.Backend.Waiting} {
					*field = []byte("1")
					if r.needResidency(s, plan) {
						t.Fatal("new engine activity did not veto sleep")
					}
					*field = nil
				}
			})
		}
	}
}

func TestSustainedMultiGPUWakeNeedsIdleCopiesAndCombinedDemand(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_EVICTION_GATE_V2", "true")
	t.Setenv("LOGOS_WAKE_COMPETITIVE_RATIO", "")
	for _, scenario := range []string{"at budget", "insufficient host RAM", "explicit threshold", "too early", "tie", "busy", "unload", "canceled", "wrong provider", "single GPU", "reserved"} {
		t.Run(scenario, func(t *testing.T) {
			f := residentFixture()
			// Both transfers must fit together even after the waiter ages.
			available := hostMarginMB + 2*(35000-500)
			if scenario == "insufficient host RAM" {
				available--
			}
			f["host_memory"].(map[string]any)["available_mb"] = available
			f["gpu_devices"] = "0,1"
			devices := f["devices"].(map[string]any)
			devices["free_memory_mb"] = 25500
			var gpus, lanes []any
			profiles := f["model_profiles"].(map[string]any)
			for i, name := range []string{"left", "right"} {
				gpus = append(gpus, map[string]any{"memory_total_mb": 48000, "memory_free_mb": 12750, "extra": map[string]int{"index": i}})
				lanes = append(lanes, map[string]any{"lane_id": name, "model": name, "runtime_state": "loaded", "sleep_state": "awake", "sleep_mode_enabled": scenario != "unload", "effective_vram_mb": 35000, "gpu_devices": strconv.Itoa(i)})
				profiles[name] = map[string]any{"engine": "vllm", "sleeping_residual_mb": 500}
			}
			if scenario == "explicit threshold" {
				t.Setenv("LOGOS_WAKE_COMPETITIVE_RATIO", "1.5")
			}
			target := profiles["org/model"].(map[string]any)
			target["loaded_vram_mb"], target["tensor_parallel_size"], target["sleeping_residual_mb"] = 60000, 2, 500
			ids := "0,1"
			if scenario == "single GPU" {
				ids = "0"
				target["loaded_vram_mb"], target["tensor_parallel_size"] = 30000, 1
			}
			devices["devices"] = gpus
			f["lanes"] = append(lanes, map[string]any{"lane_id": "target", "model": "org/model", "runtime_state": "sleeping", "sleep_state": "sleeping", "effective_vram_mb": 500, "gpu_devices": ids})
			r, s, now := residentRegistry(t, f)
			r.planner.cycle, r.planner.coldTenure = 10*time.Second, 15*time.Second
			r.demand = map[string]*modelDemand{"left": {score: 1, updated: now}, "right": {score: 1, updated: now}, "org/model": {score: 1.9, updated: now}}
			w := r.warmQueue["org/model"][0]
			w.arrived = now.Add(-40 * time.Second)
			switch scenario {
			case "too early":
				w.arrived = w.arrived.Add(time.Nanosecond)
			case "tie":
				r.demand["org/model"].score = 1.5
			case "single GPU":
				r.demand["org/model"].score = .7
			case "busy":
				s.warm.active["right"] = 1
			case "wrong provider":
				w.providers = []int64{8}
			case "canceled":
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				w.ctx = ctx
			case "reserved":
				s.benchmark = &BenchmarkReservation{model: "other", lane: "target"}
			}
			a := r.reclaim(s, "org/model", now, false)
			if scenario == "at budget" {
				if a == nil || a.command != "sleep_lane" || a.targetCommand != "wake_lane" {
					t.Fatalf("missing reversible wake path: %+v", a)
				}
			} else if a != nil {
				t.Fatalf("unexpected release %+v", a)
			}
		})
	}
}
