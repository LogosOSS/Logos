package worker

import (
	"slices"
	"time"
)

// A real first load deduplicates all waiters eligible for that provider.
// In demand and LRU mode an additional copy on an already serving peer
// cannot veto the first lane for a worker with queued requests.
func (r *Registry) coversFirstLane(s *session, model string, permit *BenchmarkReservation, acceptWarm bool) bool {
	serving := slices.ContainsFunc(s.warm.lanes, func(l warmLane) bool { return r.canUseWarmLane(s, l, model, permit) })
	if serving && acceptWarm {
		return true
	}
	for p := range s.pendingLoads {
		if p.model == model && (p != s.extra || !serving) && r.benchmarkAllows(s, model, p.lane, permit) {
			return true
		}
	}
	return false
}

// Compute alternatives per request. A peer available to a different
// caller cannot satisfy a provider-pinned waiter.
func (r *Registry) needsReclaim(s *session, model string, w *warmWaiter, now time.Time) bool {
	if w.ctx.Err() != nil || !slices.Contains(w.providers, s.Provider) {
		return false
	}
	permit := benchmarkPermit(w.ctx)
	if !r.benchmarkAllows(s, model, "", permit) {
		return false
	}
	for _, id := range w.providers {
		peer, e := r.active(id)
		if e != nil || !r.canPlan(peer) || !r.benchmarkAllows(peer, model, "", permit) {
			continue
		}
		if r.coversFirstLane(peer, model, permit, s == peer || r.planner.mode == "simple") {
			return false
		}
		if peer == s {
			continue
		}
		if a := peer.residency.action; a != nil && a.target == model {
			return false
		}
		if peer.cold != nil || now.Before(r.coldCooldown[coldKey{id, model}]) {
			continue
		}
		if p := peer.requestPlan(model); p != nil && peer.allowsPlacement(p) && peer.actions[r.replicaCommand(p)] && r.benchmarkAllows(peer, model, p.lane, permit) {
			return false
		}
	}
	return true
}
