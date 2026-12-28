package worker

import (
	"slices"
	"time"
)

// A real first load deduplicates all waiters eligible for that provider.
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

// A second serving copy can pin both workers for the lifetime of a long
// stream. Protect the prospective destination only if it can host a wider
// model that received actual work within its cold-start interval.
func (r *Registry) hasWideDemand(s *session, model string, now time.Time) bool {
	if s.residency.profiles[model].TP != 1 {
		return false
	}
	for _, other := range s.Capabilities {
		p := s.residency.profiles[other]
		d := r.demand[other]
		if p.TP < 2 || p.Source != "calibrated" || d == nil || len(d.recent) == 0 || !r.benchmarkAllows(s, other, "", nil) {
			continue
		}
		if now.Sub(d.recent[len(d.recent)-1]).Seconds() <= r.activationSeconds(s.Provider, other, p, false) || r.hasWaitingRequest(other, s.Provider) {
			return true
		}
	}
	return false
}

// A lease must predate the wait by a planner cycle. Bound any deferral by
// its age at arrival, without extending it as new work arrives. Leave at
// least half the request budget and room to activate the other worker.
func (r *Registry) deferPeerExpansion(s *session, model string, w *warmWaiter, now time.Time) bool {
	if r.planner.mode != "demand" || !r.planner.dedup || len(w.providers) < 2 || w.arrived.IsZero() || benchmarkPermit(w.ctx) != nil {
		return false
	}
	waited := now.Sub(w.arrived)
	if deadline, ok := w.ctx.Deadline(); ok && (waited >= deadline.Sub(w.arrived)/2 || deadline.Sub(now).Seconds() <= r.activationSeconds(s.Provider, model, s.residency.profiles[model], false)+r.planner.cycle.Seconds()) {
		return false
	}
	for _, id := range w.providers {
		peer := r.sessions[id]
		if peer == nil || peer == s || !r.canPlan(peer) || !slices.Contains(peer.Capabilities, model) || peer.bookedModels[model] >= bookingLimit(peer.warm.liveLanes[model]) {
			continue
		}
		for _, l := range peer.warm.lanes {
			if l.window > 0 && w.tokens > l.window || !r.canUseWarmLane(peer, l, model, nil) {
				continue
			}
			start := peer.oldestBooking(l.id, model)
			if !start.IsZero() && w.arrived.Sub(start) > max(r.planner.cycle, waited) {
				return r.hasWideDemand(s, model, now)
			}
		}
	}
	return false
}

// A fresh booking can exhaust a lane's admission step until the next
// report. Only defer expansion for a lane that fits this request.
func (r *Registry) awaitingAdmissionStatus(model string, w *warmWaiter) bool {
	if r.planner.mode != "demand" || !r.planner.dedup || benchmarkPermit(w.ctx) != nil || time.Since(w.arrived) >= r.planner.cycle {
		return false
	}
	for _, id := range w.providers {
		s := r.sessions[id]
		if s == nil || !r.canPlan(s) || !slices.Contains(s.Capabilities, model) || s.bookedModels[model] >= bookingLimit(s.warm.liveLanes[model]) {
			continue
		}
		for _, l := range s.warm.lanes {
			if l.window > 0 && w.tokens > l.window {
				continue
			}
			if l.waiting == 0 && s.warm.fresh[l.id] >= l.step && r.canUseWarmLane(s, l, model, nil) {
				return true
			}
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
	if !r.benchmarkAllows(s, model, "", permit) || r.awaitingAdmissionStatus(model, w) || r.deferPeerExpansion(s, model, w, now) {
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
		if p := peer.requestPlan(model); p != nil && !r.deferPeerExpansion(peer, model, w, now) && peer.allowsPlacement(p) && peer.actions[r.replicaCommand(p)] && r.benchmarkAllows(peer, model, p.lane, permit) {
			return false
		}
	}
	return true
}
