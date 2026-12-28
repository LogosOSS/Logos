package worker

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// GPU 0 is busy and its sleeping target cannot wake until the victim
// sleeps. A second sleeping model fits on GPU 1 without a placement change.
func drainingPair(t *testing.T, mode string) (*Registry, *session, context.CancelFunc) {
	t.Helper()
	f := residentFixture()
	f["gpu_devices"] = "0,1"
	devices := f["devices"].(map[string]any)
	devices["devices"] = append(devices["devices"].([]any), map[string]any{"health": "ok", "memory_total_mb": 24000, "memory_free_mb": 22000, "extra": map[string]int{"index": 1}})
	devices["free_memory_mb"] = 25000
	f["model_profiles"].(map[string]any)["aux"] = map[string]any{"engine": "vllm", "residency_source": "calibrated", "loaded_vram_mb": 16000}
	for model, gpu := range map[string]string{"org/model": "0", "aux": "1"} {
		f["lanes"] = append(f["lanes"].([]any), map[string]any{"lane_id": model, "model": model, "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": gpu})
	}
	r, s, now := residentRegistry(t, f)
	r.planner.mode = mode
	s.Capabilities = append(s.Capabilities, "aux")
	s.pending = make(map[string]pendingCommand)
	var stop context.CancelFunc
	s.life, stop = context.WithCancel(t.Context())
	s.warm.active["main"] = 1
	r.demand = map[string]*modelDemand{"org/model": {score: 9, updated: now}}
	r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
	a := r.reclaim(s, "org/model", now, false)
	if a == nil || a.lane != "main" || a.drainLoadedAt.IsZero() {
		stop()
		t.Fatal("missing drain")
	}
	r.beginResidency(s, a)
	synctest.Wait()
	if !s.residency.draining || s.coldPlan("aux") == nil || s.coldPlan("org/model") != nil {
		stop()
		t.Fatal("fixture cannot isolate the two wakes")
	}
	return r, s, stop
}

func TestIndependentWakeDuringDemandDrain(t *testing.T) {
	for _, mode := range []string{"demand", "lru"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, s, stop := drainingPair(t, mode)
				defer stop()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				for range 2 {
					go func() { _, _ = r.AcquireWarm(ctx, []int64{7}, "aux", 1) }()
				}
				synctest.Wait()
				if s.cold == nil || s.cold.model != "aux" || len(s.pending) != 1 || !s.residency.draining {
					t.Fatal("queued independent wake did not reach command dispatch during the drain")
				}
				// The test writer keeps the wake in dispatch until the session closes.
				// Even an idle victim may not start a second command in the meantime.
				r.mu.Lock()
				s.warm.active["main"] = 0
				r.wakeScheduler()
				r.mu.Unlock()
				synctest.Wait()
				if !s.residency.draining || len(s.pending) != 1 || s.cold == nil {
					t.Fatal("concurrent commands or abandoned drain")
				}
				cancel()
				stop()
				synctest.Wait()
				if s.cold != nil || s.residency.mutating() || len(s.pending) > 0 {
					t.Fatal("session close leaked a reservation")
				}
			})
		})
	}
}

func TestCanceledWakeReleasesDrainForExclusiveCommand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, stop := drainingPair(t, "demand")
		defer stop()
		gate := make(chan struct{})
		r.ColdGuards = coldGuardsFunc(func(ctx context.Context, _ int64, model, _ string, _ bool) (bool, error) {
			if model == "aux" {
				select {
				case <-gate:
				case <-ctx.Done():
					return false, ctx.Err()
				}
			}
			return true, nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _, _ = r.AcquireWarm(ctx, []int64{7}, "aux", 1) }()
		synctest.Wait()
		r.mu.Lock()
		s.warm.active["main"] = 0
		r.wakeScheduler()
		r.mu.Unlock()
		synctest.Wait()
		if s.cold == nil || len(s.pending) != 0 || !s.residency.draining {
			t.Fatal("drain bypassed wake reservation")
		}
		cancel()
		synctest.Wait()
		close(gate)
		synctest.Wait()
		if s.cold != nil || len(s.pending) != 1 || !s.residency.draining || s.residency.waitingForIdle {
			t.Fatal("drain did not resume after cancellation")
		}
		// A busy status arriving after the final guard must not admit another wake.
		s.warm.active["main"] = 1
		if _, p := r.coldCandidateLocked("aux", []int64{7}, nil); p != nil {
			t.Fatal("started wake during sleep command")
		}
	})
}

func TestWakeDuringDrainRechecksPlacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, stop := drainingPair(t, "demand")
		defer stop()
		_, p := r.coldCandidateLocked("aux", []int64{7}, nil)
		if p == nil {
			t.Fatal("disjoint wake refused")
		}
		r.enqueueWarm("aux", &warmWaiter{ctx: t.Context(), providers: []int64{7}})
		s.cold = p
		if !r.stillNeedsCold(s, p) {
			t.Fatal("could not dispatch reserved wake")
		}
		if _, next := r.coldCandidateLocked("aux", []int64{7}, nil); next != nil {
			t.Fatal("double reservation")
		}
		if s.allowsPlacement(&coldProposal{action: "add_lane", model: "new"}) {
			t.Fatal("accepted a new load during drain")
		}
		for i := range s.residency.rows {
			l := &s.residency.rows[i]
			if l.Model == "org/model" {
				for _, selector := range []string{"1", "0,1", "auto", "invalid"} {
					l.Occupied = selector
					if r.stillNeedsCold(s, p) {
						t.Errorf("wake allowed after drain target placement changed to %q", selector)
					}
				}
				l.Occupied = "0"
			}
		}
		s.warm.active["main"] = 0
		if r.stillNeedsCold(s, p) {
			t.Fatal("independent wake could race with a drain that became idle")
		}
		s.warm.active["main"] = 1
		s.residency.rows[0].Occupied = "1"
		if r.stillNeedsCold(s, p) {
			t.Fatal("wake overlaps the draining victim")
		}
		s.residency.rows[0].Occupied = "0"
		s.residency.action.target = "new"
		if r.stillNeedsCold(s, p) {
			t.Fatal("assumed a placement for a future cold load")
		}
		s.cold = nil
	})
}

func TestCancelDrainLeavesWakeReserved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, stop := drainingPair(t, "demand")
		defer stop()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() { _, _ = r.AcquireWarm(ctx, []int64{7}, "aux", 1) }()
		synctest.Wait()
		r.mu.Lock()
		wake := s.cold
		delete(r.warmQueue, "org/model")
		r.wakeScheduler()
		r.mu.Unlock()
		synctest.Wait()
		if s.residency.mutating() || s.residency.waitingForIdle || s.residency.blocked("main") {
			t.Fatal("target cancellation did not release drain")
		}
		if wake == nil || s.cold != wake || len(s.pending) != 1 {
			t.Fatal("target cancellation lost independent wake reservation")
		}
	})
}

func TestIndependentWakePreventsEvictionOnPeer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _, stop := drainingPair(t, "demand")
		defer stop()
		peer := &session{}
		peer.Provider = 8
		w := &warmWaiter{ctx: t.Context(), providers: []int64{7, 8}}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.needsReclaim(peer, "aux", w, time.Now()) {
			t.Error("unnecessary eviction despite a feasible wake on the other provider")
		}
		w.providers = []int64{8}
		if !r.needsReclaim(peer, "aux", w, time.Now()) {
			t.Error("ignored provider constraint")
		}
	})
}
