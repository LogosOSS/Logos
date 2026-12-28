package worker

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"
)

func TestStalledReclaimUsesOnlyOutstandingLeases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := residentFixture()
		l := f["lanes"].([]any)[0].(map[string]any)
		l["context_length"] = 10000
		r, s, now := residentRegistry(t, f)
		r.latency = map[latencyKey]latencyValue{
			{"resident", 7, "ttft"}: {seconds: .02, count: 1},
			{"org/model", 7, "e2e"}: {seconds: 4, count: 1},
		}
		lease := r.acquireWarmLocked([]int64{7}, "resident", 1, 0, nil)
		if lease == nil {
			t.Fatal("expected a lease on the blocking lane")
		}
		defer lease.Release()
		s.warm.observe(s.Runtime)
		check := func(queue, reclaim, overhead float64) {
			t.Helper()
			state, ok := r.Estimate(7, "org/model", 0)
			if !ok || state.Tier != "cold_reclaim" || state.Queue != queue || state.Reclaim != reclaim || state.Overhead != overhead || state.Seconds != queue+reclaim+overhead {
				t.Fatalf("got %+v, want queue %g, reclaim %g and overhead %g", state, queue, reclaim, overhead)
			}
		}
		check(4, 6, 45)
		time.Sleep(40 * time.Second)
		// The target has been waiting for 25s. Include the 4s of model backlog
		// once. Older canceled and out-of-scope waiters cannot inflate the stall.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r.warmQueue["org/model"] = []*warmWaiter{
			{ctx: t.Context(), arrived: now.Add(15 * time.Second), providers: []int64{7}},
			{ctx: t.Context(), arrived: now, providers: []int64{8}},
			{ctx: ctx, arrived: now, providers: []int64{7}},
		}
		if plan := r.reclaim(s, "org/model", time.Now(), true); plan == nil || plan.stallSeconds != 25 {
			t.Fatalf("expected a 25s stall for the eligible waiter, got %+v", plan)
		}
		r.warmQueue["org/model"] = r.warmQueue["org/model"][:1]
		check(4, 21, 45)
		r.latency[latencyKey{"org/model", 7, "cold_reclaim"}] = latencyValue{seconds: 17, count: 1}
		check(4, 0, 17)
		delete(r.latency, latencyKey{"org/model", 7, "cold_reclaim"})
		lease.Release()
		if len(s.warm.started) != 0 {
			t.Fatal("retained a released reservation")
		}
		check(4, 3, 45)
	})
}

func TestDrainStallRequiresCurrentMatchingTelemetry(t *testing.T) {
	r, s, now := residentRegistry(t, residentFixture())
	victim := residencyAction{model: "resident", lane: "main"}
	s.warm.started = map[string]map[*WarmLease]time.Time{
		"other": {{model: "resident"}: now.Add(-80 * time.Second)},
		"main":  {{model: "unrelated"}: now.Add(-90 * time.Second), {model: "resident"}: now.Add(-60 * time.Second), {model: "resident"}: now.Add(-10 * time.Second)},
	}
	for _, tc := range []struct {
		name          string
		rate, service float64
		window        int
		want          float64
	}{
		{"oldest concurrent reservation", .02, 6, 10000, 60},
		{"near context horizon", .01, 6, 10000, 40},
		{"beyond context horizon", .005, 6, 10000, 0},
		{"within typical service", .02, 70, 10000, 0},
		{"missing context", .02, 6, 0, 0},
		{"missing decode rate", 0, 6, 10000, 0},
		{"invalid decode rate", math.Inf(1), 6, 10000, 0},
		{"undefined decode rate", math.NaN(), 6, 10000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.warm.lanes[0].window, s.warm.lanes[0].service = tc.window, tc.service
			r.latency = map[latencyKey]latencyValue{{"resident", 7, "ttft"}: {seconds: tc.rate, count: 1}}
			if got := r.drainStall(s, victim, now); got != tc.want {
				t.Fatalf("got %g, want %g", got, tc.want)
			}
		})
	}
}

func TestStalledReclaimRequiresQueuedTargetAndNecessaryVictim(t *testing.T) {
	r, s, now := residentRegistry(t, residentFixture())
	s.warm.lanes = []warmLane{{id: "main", model: "resident", window: 10000}, {id: "other", model: "resident", window: 10000}}
	s.warm.started = map[string]map[*WarmLease]time.Time{
		"other": {{model: "resident"}: now.Add(-80 * time.Second)},
	}
	r.latency = map[latencyKey]latencyValue{{"resident", 7, "ttft"}: {seconds: .02, count: 1}}
	r.warmQueue["org/model"][0].arrived = now.Add(-100 * time.Second)
	step := reclaimStep{action: residencyAction{model: "resident", lane: "main", reclaimSeconds: 6}}
	plan := &coldProposal{model: "org/model", action: "add_lane"}
	check := func(want float64) {
		t.Helper()
		a := r.estimatedReclaim(s, []reclaimStep{step}, plan, nil, now)
		if a.stallSeconds != want || a.reclaimSeconds != 6 {
			t.Fatal(a)
		}
	}
	check(0)
	s.warm.started["main"] = map[*WarmLease]time.Time{{model: "resident"}: now.Add(-30 * time.Second)}
	check(30)
	r.warmQueue = nil
	check(0)
}
