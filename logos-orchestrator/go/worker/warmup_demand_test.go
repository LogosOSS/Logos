package worker

import (
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestWarmupCountsLatentDemandEvenWhenServing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, residentFixture())
		r.planner.mode = "demand"
		r.warmQueue = nil
		check := func(want float64, n uint64) {
			t.Helper()
			rows := r.DemandSnapshot()
			if len(rows) != 1 || rows[0].Model != "resident" || rows[0].Count != n || math.Abs(rows[0].Score-want) > 1e-8 {
				t.Fatalf("demand=%+v want score %g, count %d", rows, want, n)
			}
		}
		if !r.Announce("resident", []int64{s.Provider}) || len(r.hints) > 0 || s.cold != nil {
			t.Fatal("warmup scheduled duplicate work")
		}
		check(.5, 1)
		for range 4 {
			r.RecordDemand("resident", false)
		}
		check(4.5, 5)
		time.Sleep(r.planner.cycle)
		check(3.15, 5)
		r.Announce("resident", []int64{s.Provider})
		r.demandPending = true
		r.applyDemandHint(time.Now())
		check(2.555, 6)
	})
}

func TestWarmupOnlyUsesPermittedWorkers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, _ := residentRegistry(t, sleepingPair())
		r.planner.mode = "lru"
		r.warmQueue = nil
		r.coldDisabled = true
		if r.Announce("resident", []int64{s.Provider}) {
			t.Fatal("disabled planner accepted warmup")
		}
		r.coldDisabled = false
		r.Announce("resident", nil)
		if len(r.DemandSnapshot()) != 0 || len(r.hints) != 0 {
			t.Fatal("no permitted local placement")
		}
		// The permitted worker is offline. A different worker could wake the model.
		for range 3 {
			r.Announce("resident", []int64{8})
		}
		if len(r.DemandSnapshot()) != 1 || r.DemandSnapshot()[0].Score != 1.5 {
			t.Fatal("missing warmup demand")
		}
		if s.cold != nil || r.replicaPlan(s, "resident", time.Now()) != nil {
			t.Fatal("warmup escaped its permitted placement")
		}
		r.RecordDemand("resident", false)
		if r.replicaPlan(s, "resident", time.Now()) == nil {
			t.Fatal("actual traffic cannot wake a sleeping replica")
		}
	})
}
