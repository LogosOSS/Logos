package worker

import (
	"context"
	"testing"
	"time"
)

func queuedPeers(t *testing.T, mode string, first, second map[string]any) (*Registry, *session, *session, time.Time) {
	t.Helper()
	r, a, now := residentRegistry(t, first)
	_, b, _ := residentRegistry(t, second)
	b.Provider = 8
	r.sessions[8] = b
	r.planner.mode = mode
	r.planner.ettft = true
	r.warmQueue = nil
	return r, a, b, now
}

func busyPeer() map[string]any {
	f := residentFixture()
	row := f["lanes"].([]any)[0].(map[string]any)
	row["model"] = "org/model"
	row["backend_metrics"] = map[string]int{"queue_waiting": 2}
	return f
}

func TestQueuePlacementKeepsProviderScopesIndependent(t *testing.T) {
	for _, mode := range []string{"demand", "lru", "simple"} {
		r, a, b, now := queuedPeers(t, mode, coldFixture(), residentFixture())
		r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: []int64{a.Provider, b.Provider}})
		if got := r.reclaim(b, "org/model", now, false); got != nil {
			t.Fatal("free first lane already available")
		}
		ctx, cancel := context.WithCancel(t.Context())
		r.enqueueWarm("org/model", &warmWaiter{ctx: ctx, providers: []int64{b.Provider}})
		if got := r.reclaim(b, "org/model", now, false); got == nil {
			t.Errorf("%s: another waiter's providers suppressed pinned request", mode)
		}
		cancel()
		if got := r.reclaim(b, "org/model", now, false); got != nil {
			t.Fatal("abandoned pinned request still forces reclaim")
		}
	}
}

func TestQueuePlacementServingPeerAndFirstLane(t *testing.T) {
	for _, mode := range []string{"demand", "lru", "simple"} {
		for _, reclaim := range []bool{false, true} {
			f := coldFixture()
			if reclaim {
				f = residentFixture()
			}
			r, a, b, now := queuedPeers(t, mode, busyPeer(), f)
			providers := []int64{a.Provider, b.Provider}
			r.enqueueWarm("org/model", &warmWaiter{ctx: t.Context(), providers: providers})
			if got := r.reclaim(a, "org/model", now, false); got != nil {
				t.Fatal("reclaimed on the serving worker")
			}
			check := func(want bool) {
				t.Helper()
				var planned bool
				if reclaim {
					planned = r.reclaim(b, "org/model", now, false) != nil
				} else {
					target, _ := r.coldCandidateLocked("org/model", providers, nil)
					planned = target == b
				}
				if planned != want {
					t.Errorf("%s reclaim=%v, got %v, want %v", mode, reclaim, planned, want)
				}
			}
			check(mode != "simple")
			a.cold = &coldProposal{model: "org/model", lane: "first"}
			check(false)
			a.extra = a.cold
			check(mode != "simple")
		}
	}
}

func TestReclaimHonorsPendingPlacementsAndModelRemoval(t *testing.T) {
	r, a, b, now := queuedPeers(t, "demand", residentFixture(), residentFixture())
	w := &warmWaiter{ctx: t.Context(), providers: []int64{a.Provider, b.Provider}}
	if !r.needsReclaim(b, "org/model", w, now) {
		t.Fatal("missing initial demand")
	}
	a.residency.action = &residencyAction{target: "org/model"}
	if r.needsReclaim(b, "org/model", w, now) {
		t.Fatal("duplicate eviction while peer frees capacity")
	}
	a.residency.action = nil
	b.deletedModels = map[string]bool{"org/model": true}
	if r.needsReclaim(b, "org/model", w, now) {
		t.Fatal("eviction for a model removed after enqueue")
	}
}

func (r *Registry) coldCandidateLocked(model string, providers []int64, permit *BenchmarkReservation) (*session, *coldProposal) {
	ctx := context.Background()
	if permit != nil {
		ctx = permit.Context(ctx)
	}
	return r.queuedColdCandidate(model, &warmWaiter{ctx: ctx, providers: providers})
}
