package worker

import (
	"context"
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

// A serving model has one running request and one waiting inside its engine.
// A second model cannot load until that lane drains. All times are simulated.
func TestContendedDrainTenure(t *testing.T) {
	for _, tc := range []struct {
		mode                          string
		age, tenure, target, resident int
		wantDrain                     bool
	}{
		{"simple", 30, 15, 8, 1, false},
		{"demand", 10, 15, 8, 1, false},
		{"demand", 15, 15, 8, 1, true},
		{"demand", 10, 7, 8, 1, true},
		{"demand", 100, 15, 8, 1, true},
		{"lru", 100, 15, 8, 1, true},
		{"demand", 100, 15, 8, 0, true},
		{"demand", 100, 15, 1, 0, false},
		{"lru", 100, 15, 1, 0, false},
		{"demand", 100, 15, 2, 1, false},
		{"demand", 100, 15, 3, 1, true},
		{"lru", 100, 15, 8, 8, false},
		{"lru", 100, 15, 8, 10, false},
	} {
		t.Setenv("LOGOS_RESIDENCY_POLICY", tc.mode)
		t.Setenv("LOGOS_LANE_MIN_TENURE_S", "5")
		t.Setenv("LOGOS_LANE_COLD_WAITER_TENURE_S", strconv.Itoa(tc.tenure))
		f := residentFixture()
		lane := f["lanes"].([]any)[0].(map[string]any)
		lane["active_requests"] = 1
		lane["backend_metrics"] = map[string]any{"queue_waiting": 1}
		empty := residentFixture()
		empty["lanes"] = []any{}
		r, s, now := residentRegistry(t, empty)
		r.demand = map[string]*modelDemand{"org/model": {score: 8, updated: now}, "resident": {score: 3, updated: now}}
		r.warmQueue = make(map[string][]*warmWaiter)
		for model, count := range map[string]int{"resident": tc.resident, "org/model": tc.target} {
			for range count {
				r.enqueueWarm(model, &warmWaiter{ctx: t.Context(), providers: []int64{7}, arrived: now.Add(-time.Duration(tc.age+1) * time.Second)})
			}
		}
		s.Runtime = coldRuntime(t, f)
		s.warm.observe(s.Runtime)
		s.residency.observe(s, now.Add(-time.Duration(tc.age)*time.Second))
		if s.coldPlan("org/model") != nil {
			t.Fatal("fixture unexpectedly has spare memory")
		}
		action := r.reclaim(s, "org/model", now, false)
		if (action != nil) != tc.wantDrain {
			t.Errorf("%+v: planned %v", tc, action)
		}
	}
}

func TestDrainRespectsSiblingWorkAndDemandDecay(t *testing.T) {
	f := residentFixture()
	lane := f["lanes"].([]any)[0].(map[string]any)
	lane["active_requests"] = 20
	f["lanes"] = append(f["lanes"].([]any), map[string]any{"lane_id": "other", "gpu_devices": "1", "effective_vram_mb": 20000, "model": "resident", "runtime_state": "running", "active_requests": 1, "backend_metrics": map[string]int{"queue_waiting": 1}})
	dev := f["devices"].(map[string]any)
	dev["devices"] = append(dev["devices"].([]any), map[string]any{"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 3000, "extra": map[string]int{"index": 1}})
	dev["free_memory_mb"] = 6000
	f["gpu_devices"] = "all"
	r, s, now := residentRegistry(t, f)
	r.planner.mode = "lru"
	r.demand = map[string]*modelDemand{"org/model": {score: 3, updated: now}, "resident": {score: 20, updated: now}}
	add := func() { r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}}) }
	add()
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("ignored sibling active and queued requests")
	}
	add()
	if r.reclaim(s, "org/model", now, false) == nil {
		t.Fatal("counted the victim's active work as waiting or ignored threshold equality")
	}
	if r.reclaim(s, "org/model", now.Add(r.planner.cycle), false) != nil {
		t.Fatal("started a new drain after demand dropped below the floor")
	}
}

func TestColdTenureFollowsLiveWaiters(t *testing.T) {
	t.Setenv("LOGOS_RESIDENCY_POLICY", "demand")
	t.Setenv("LOGOS_LANE_COLD_WAITER_TENURE_S", " 7.5 ")
	t.Setenv("LOGOS_LANE_MIN_TENURE_S", "0")
	f := residentFixture()
	lane := f["lanes"].([]any)[0].(map[string]any)
	lane["sleep_state"] = "sleeping"
	r, s, now := residentRegistry(t, f)
	r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	if r.laneTenure(7, "resident") != 0 {
		t.Fatal("wake extended tenure")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.enqueueWarm("org/model", &warmWaiter{ctx: ctx, providers: []int64{7}})
	lane["model"] = "org/model"
	lane["sleep_state"] = "awake"
	s.Runtime = coldRuntime(t, f)
	s.warm.observe(s.Runtime)
	s.residency.observe(s, now)
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	if r.laneTenure(7, "org/model") != 7500*time.Millisecond || r.laneTenure(8, "org/model") != 0 {
		t.Fatal("cold waiter lost placement or provider scope")
	}
	cancel()
	if r.laneTenure(7, "org/model") != 0 {
		t.Fatal("canceled or warm waiter extended tenure")
	}
}

func TestDemandDrainWaitsForLeasesAndRechecksTarget(t *testing.T) {
	for _, change := range []string{"finish", "abandon", "reload"} {
		synctest.Test(t, func(t *testing.T) {
			r, s, now := residentRegistry(t, residentFixture())
			r.planner.mode = "demand"
			r.stale = time.Hour
			r.StreamTimeout = 150 * time.Second
			s.life = t.Context()
			s.pending = make(map[string]pendingCommand)
			s.warm.active["main"] = 1
			r.demand = map[string]*modelDemand{"org/model": {score: 4, updated: now}}
			r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
			r.enqueueWarm("resident", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
			a := r.reclaim(s, "org/model", now, false)
			if a == nil || a.drainLoadedAt.IsZero() {
				t.Fatal("missing drain")
			}
			r.beginResidency(s, a)
			synctest.Wait()
			time.Sleep(125 * time.Second)
			synctest.Wait()
			if !s.residency.draining || len(s.pending) != 0 {
				t.Fatal("drain expired early or dispatched with an active lease")
			}
			r.mu.Lock()
			switch change {
			case "abandon":
				delete(r.warmQueue, "org/model")
			case "reload":
				s.residency.ages["main"].loaded = time.Now()
			}
			s.warm.active["main"] = 0
			r.wakeScheduler()
			r.mu.Unlock()
			synctest.Wait()
			// The nil writer blocks a guarded command before any I/O.
			r.mu.Lock()
			pending := len(s.pending)
			r.mu.Unlock()
			if (pending == 1) != (change == "finish") {
				t.Fatalf("change=%s, pending=%d", change, pending)
			}
			time.Sleep(26 * time.Second)
			synctest.Wait()
			if s.residency.draining || s.residency.action != nil || len(s.pending) != 0 {
				t.Fatal("drain outlived its budget")
			}
		})
	}
}

func TestCancelLastWaiterReleasesDrainWithoutNewStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, now := residentRegistry(t, residentFixture())
		r.planner.mode = "demand"
		s.life = t.Context()
		s.warm.active["main"] = 1
		r.warmQueue = nil
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for range 2 {
			r.RecordDemand("org/model", false)
			go func() {
				if lease, err := r.AcquireWarm(ctx, []int64{7}, "org/model", 5); lease != nil || err != context.Canceled {
					t.Errorf("waiting for cold placement: lease=%v error=%v", lease, err)
				}
			}()
		}
		synctest.Wait()
		r.mu.Lock()
		premature := r.reclaim(s, "org/model", now, false)
		r.mu.Unlock()
		if premature != nil {
			t.Fatal("two queued requests without previous demand started a drain")
		}
		// A previous request can contribute demand after it left the queue.
		r.RecordDemand("org/model", false)
		r.mu.Lock()
		a := r.reclaim(s, "org/model", time.Now(), false)
		if a == nil {
			r.mu.Unlock()
			t.Fatal("missing drain at the demand floor")
		}
		r.beginResidency(s, a)
		r.mu.Unlock()
		synctest.Wait()
		if !s.residency.draining {
			t.Fatal("admission was not suspended")
		}
		cancel()
		synctest.Wait()
		if s.residency.draining || s.residency.action != nil || len(r.warmQueue) != 0 || s.warm.active["main"] != 1 {
			t.Fatal("admission still suspended after both target waiters canceled")
		}
	})
}

func TestNewBookingDuringGuardDoesNotStartDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, now := residentRegistry(t, residentFixture())
		s.life = t.Context()
		r.planner.mode = "simple"
		guard := make(chan struct{})
		r.ColdGuards = coldGuardsFunc(func(context.Context, int64, string, string, bool) (bool, error) {
			<-guard
			return true, nil
		})
		a := r.reclaim(s, "org/model", now, false)
		if a == nil {
			t.Fatal("missing idle proposal")
		}
		r.beginResidency(s, a)
		synctest.Wait()
		r.mu.Lock()
		lease := r.acquireWarmLocked([]int64{7}, "resident", 5, 0, nil)
		r.mu.Unlock()
		close(guard)
		if lease == nil {
			t.Fatal("could not book before guard finished")
		}
		defer lease.Release()
		synctest.Wait()
		if s.residency.draining || s.residency.action != nil || len(s.pending) != 0 {
			t.Error("idle proposal suspended admission after a booking")
		}
	})
}
