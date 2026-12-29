package worker

import (
	"context"
	"testing"
)

func TestDemandAdmissionStepDoesNotRequireAnotherWorker(t *testing.T) {
	for _, scenario := range []string{"fresh", "exact fit", "short window", "mixed windows", "canceled ahead", "draining", "engine waiting", "stale", "pinned", "full", "no dedup", "lru"} {
		t.Run(scenario, func(t *testing.T) {
			for _, reclaim := range []bool{false, true} {
				f := coldFixture()
				if reclaim {
					f = residentFixture()
				}
				r, peer, free, now := queuedPeers(t, "demand", busyPeer(), f)
				r.planner.dedup = true
				l := &peer.warm.lanes[0]
				l.waiting = 0
				peer.warm.fresh[l.id] = l.step
				w := &warmWaiter{ctx: t.Context(), arrived: now, providers: []int64{peer.Provider, free.Provider}}
				switch scenario {
				case "exact fit":
					l.window, w.tokens = 8192, 8192
				case "short window", "mixed windows":
					l.window, w.tokens = 4096, 8192
					if scenario == "mixed windows" {
						// Only the lane with measured engine pressure fits.
						other := *l
						other.id, other.window, other.waiting = "wide", 8192, 1
						peer.warm.lanes = append(peer.warm.lanes, other)
					}
				case "canceled ahead":
					stale, cancel := context.WithCancel(t.Context())
					r.enqueueWarm(l.model, &warmWaiter{ctx: stale, providers: w.providers, arrived: now.Add(-r.planner.cycle)})
					cancel()
				case "draining":
					peer.residency.draining = true
					peer.residency.action = &residencyAction{lane: l.id}
				case "engine waiting":
					l.waiting = 1
				case "stale":
					w.arrived = now.Add(-r.planner.cycle)
				case "pinned":
					w.providers = []int64{free.Provider}
				case "full":
					peer.bookedModels = map[string]int{l.model: bookingLimit(peer.warm.liveLanes[l.model])}
				case "no dedup":
					r.planner.dedup = false
				case "lru":
					r.planner.mode = "lru"
				}
				r.enqueueWarm(l.model, w)
				want := scenario != "fresh" && scenario != "canceled ahead" && scenario != "exact fit"
				if reclaim {
					if got := r.reclaim(free, l.model, now, false) != nil; got != want {
						t.Fatalf("reclaim=%t want=%t", got, want)
					}
				} else {
					chosen, _ := r.queuedColdCandidate(l.model, w)
					if got := chosen == free; got != want {
						t.Fatalf("cold=%t want=%t", got, want)
					}
				}
			}
		})
	}
}
