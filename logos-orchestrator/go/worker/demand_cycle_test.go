package worker

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestDemandCycleBurst(t *testing.T) {
	for _, mode := range []string{"demand", "lru"} {
		for _, n := range []int{4, 3, 5} {
			synctest.Test(t, func(t *testing.T) {
				r, s, _ := residentRegistry(t, residentFixture())
				r.planner.mode = mode
				s.warm.active["main"] = 1
				r.warmQueue = nil
				s.life = t.Context()
				go r.residencyLoop(s)
				synctest.Wait()
				time.Sleep(r.planner.cycle - time.Millisecond)
				for range n - 2 {
					r.RecordDemand("org/model", false)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				for range 2 {
					r.RecordDemand("org/model", false)
					go func() {
						if lease, err := r.AcquireWarm(ctx, []int64{7}, "org/model", 1); lease != nil || err != context.Canceled {
							t.Errorf("lease %v err %v", lease, err)
						}
					}()
				}
				synctest.Wait()
				time.Sleep(time.Millisecond)
				synctest.Wait()
				d := r.DemandSnapshot()[0]
				want := float64(n) * .7
				if n == 5 {
					want = 3.85
				}
				if math.Abs(d.Score-want) > 1e-8 || s.residency.draining != (want >= 3) {
					t.Errorf("%s n=%d score=%.5f drain=%t want score=%.2f drain=%t", mode, n, d.Score, s.residency.draining, want, want >= 3)
				}
				cancel()
				synctest.Wait()
				if s.residency.draining || len(r.warmQueue) > 0 || s.warm.active["main"] != 1 || r.DemandSnapshot()[0].Count != uint64(n) {
					t.Error("cancellation lost demand or retained a drain")
				}
			})
		}
	}
}

func TestDemandUpdatesFollowSharedCycles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, residentFixture())
		r.planner.mode = "demand"
		r.warmQueue = nil
		s.life = t.Context()
		go r.residencyLoop(s)
		r.RecordDemand("target", false)
		time.Sleep(r.planner.cycle / 2)
		r.RecordDemand("target", true)
		r.RecordDemand("other", false)
		check := func(target, other float64) {
			t.Helper()
			synctest.Wait()
			rows := r.DemandSnapshot()
			if len(rows) != 2 {
				t.Fatal(rows)
			}
			for _, d := range rows {
				want, count := target, uint64(2)
				if d.Model == "other" {
					want, count = other, 1
				}
				if math.Abs(d.Score-want) > 1e-8 || d.Count != count {
					t.Fatalf("demand=%+v want score %g, count %d", d, want, count)
				}
			}
		}
		check(1.5, 1)
		time.Sleep(r.planner.cycle / 2)
		check(1.05, .7)
		time.Sleep(r.planner.cycle)
		check(.735, .49)
		time.Sleep(r.planner.cycle * 13)
		check(0, 0)
	})
}

func TestBlockedArrivalsShareHintDecayAcrossWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, residentFixture())
		r.planner.mode = "demand"
		r.warmQueue = nil
		s.life = t.Context()
		s.warm.active["main"] = 1
		_, second, _ := residentRegistry(t, residentFixture())
		second.Provider = 8
		second.life = t.Context()
		// Both workers can see demand. Only the first has an evictable lane.
		second.residency.rows = nil
		r.sessions[8] = second
		for _, session := range r.sessions {
			session.demandWake = make(chan struct{}, 1)
			go r.residencyLoop(session)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for i, want := range []float64{.7, 1.19, 1.533, 1.7731, 2.29117, 2.653819, 2.9076733, 3.08537131} {
			r.RecordDemand("org/model", false)
			go func() { _, _ = r.AcquireWarm(ctx, []int64{7, 8}, "org/model", 1) }()
			synctest.Wait()
			d := r.DemandSnapshot()[0]
			if math.Abs(d.Score-want) > 1e-8 || d.Count != uint64(i+1) || s.residency.draining != (want >= 3) {
				t.Fatalf("arrival %d demand=%+v drain=%t want score %g drain=%t", i+1, d, s.residency.draining, want, want >= 3)
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		synctest.Wait()
		if s.residency.draining || len(r.warmQueue) != 0 || r.DemandSnapshot()[0].Count != 8 {
			t.Fatal("cancellation did not release the drain while preserving demand")
		}
	})
}

func TestDemandCycleCoalescesBlockedArrivals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, residentFixture())
		r.planner.mode = "lru"
		s.life = t.Context()
		s.demandWake = make(chan struct{}, 1)
		s.warm.active["main"] = 1
		s.cold = &coldProposal{model: "org/model"}
		r.hintDemandCycle("org/model", r.warmQueue["org/model"][0])
		if r.demandPending {
			t.Fatal("direct placement triggered extra cycle")
		}
		s.cold = nil
		r.warmQueue = nil
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		for range 4 {
			r.RecordDemand("org/model", false)
			go func() { _, _ = r.AcquireWarm(ctx, []int64{7}, "org/model", 1) }()
		}
		synctest.Wait()
		go r.residencyLoop(s)
		synctest.Wait()
		if d := r.DemandSnapshot()[0]; math.Abs(d.Score-2.8) > 1e-8 || d.Count != 4 || s.residency.draining {
			t.Fatalf("expected one decay and no drain, got %+v drain=%t", d, s.residency.draining)
		}
		cancel()
		synctest.Wait()
	})
}

func TestDemandHintRequiresUsableStatus(t *testing.T) {
	r, s, _ := residentRegistry(t, residentFixture())
	r.planner.mode = "demand"
	s.demandWake = make(chan struct{}, 1)
	s.HasStatus = false
	r.hintDemandCycle("org/model", r.warmQueue["org/model"][0])
	if r.demandPending || len(s.demandWake) > 0 {
		t.Fatal("session handshake consumed unrelated demand")
	}
}
