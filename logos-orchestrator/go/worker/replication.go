package worker

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// Count only existing lanes that can serve independently of a pending load.
// A first load stays exclusive. A speculative addition on a serving worker
// can coexist with the first lane on another worker. Recheck both reservations
// under the same rules even if the second worker has reserved its lane since.
func (r *Registry) demandConflict(target, peer *session, model string) bool {
	if target == peer || peer.cold == nil {
		return false
	}
	additional := r.servesModel(target, model)
	if additional && target.extra != nil && target.extra.model == model {
		return false
	}
	for p := range peer.pendingLoads {
		if p.model == model && (p != peer.extra || r.planner.dedup && (additional || !r.servesModel(peer, model))) {
			return true
		}
	}
	return false
}

func (r *Registry) servesModel(s *session, model string) bool {
	return slices.ContainsFunc(s.warm.lanes, func(l warmLane) bool { return r.canUseWarmLane(s, l, model, nil) })
}

// A speculative replica can consume reported free capacity only. Queued work
// needing its first lane, including work on another model, takes precedence.
func (r *Registry) replicaPlan(s *session, model string, now time.Time) *coldProposal {
	score := r.demand[model].replicaValue(now, r.planner.cycle)
	if r.benchmarkHeldLocked(s.Provider, model, "") || r.planner.mode == "simple" || !r.canPlan(s) || s.residency.mutating() || now.Before(r.coldCooldown[coldKey{s.Provider, model}]) || !slices.Contains(s.Capabilities, model) || score < 0.5 {
		return nil
	}
	for target, queue := range r.warmQueue {
		if len(queue) > 0 && target != model {
			return nil
		}
	}
	loaded, pressure := 0, 0
	for _, session := range r.sessions {
		if !r.canPlan(session) {
			continue
		}
		if r.demandConflict(s, session, model) {
			return nil
		}
		for _, l := range session.warm.lanes {
			if l.model == model {
				if r.planner.mode == "demand" && r.planner.dedup && session != s && !r.servesModel(s, model) && r.canUseWarmLane(session, l, model, nil) {
					start := session.oldestBooking(l.id, model)
					if !start.IsZero() && now.Sub(start) > r.planner.cycle && r.hasWideDemand(s, model, now) {
						return nil
					}
				}
				loaded++
				pressure += max(session.warm.active[l.id], int(l.waiting+l.running))
			}
		}
	}
	if loaded == 0 {
		p := s.coldPlan(model)
		if p != nil && (p.action == "wake_lane" || score >= 1) {
			return p
		}
		return nil
	}
	sleeping := slices.ContainsFunc(s.residency.rows, func(l coldLane) bool { return l.Model == model && l.Sleep == "sleeping" })
	if sleeping && r.servesModel(s, model) {
		// With recent multi-GPU demand, apply the remote standby pressure
		// floor to a local sibling too, unless the model has a waiter.
		if r.planner.mode == "demand" && r.planner.dedup && pressure < 4 && len(r.warmQueue[model]) == 0 && r.hasWideDemand(s, model, now) {
			return nil
		}
		return planPlacement(s, model, true)
	}
	if !r.planner.replicate || score < 2 || sleeping && pressure+len(r.warmQueue[model]) < 4 {
		return nil
	}
	return planPlacement(s, model, true)
}
func (r *Registry) maybeReplicate(s *session, now time.Time) bool {
	if r.planner.mode == "simple" {
		best := r.chooseSimpleReplica(now)
		if best.plan == nil {
			return false
		}
		best.target.extraWindow = r.pressure[best.plan.model]
		delete(r.pressure, best.plan.model)
		r.startReplica(best.target, best.plan)
		return true
	}
	return r.startDemandReplica(s, now, "")
}

// Serve the confirmed lane first. A short demand signal on other GPUs can
// expire before the next cycle, so allow one independent wake immediately.
// The completion of a speculative wake never starts another one.
func (r *Registry) afterQueuedWake(s *session, p *coldProposal) {
	if n, _ := r.waitingOn(s.Provider, p.model); n == 0 || !r.canPlan(s) {
		return
	}
	r.dispatchWarm(p.model)
	if s.cold == nil && len(r.warmQueue) == 0 {
		r.startDemandReplica(s, time.Now(), p.lane)
	}
}

func (s *session) independentWake(first string, p *coldProposal) bool {
	if p.action != "wake_lane" {
		return false
	}
	a, ok := s.residency.lane(first)
	if !ok || !slices.ContainsFunc(s.warm.lanes, func(l warmLane) bool { return l.id == first && l.model == a.Model }) || a.Model == p.model {
		return false
	}
	b, ok := s.residency.lane(p.lane)
	if !ok || b.Model != p.model {
		return false
	}
	return disjointGPUs(a, b)
}

func disjointGPUs(a, b coldLane) bool {
	used, ok := a.gpuIDs()
	if !ok || len(used) == 0 {
		return false
	}
	next, ok := b.gpuIDs()
	return ok && len(next) > 0 && !slices.ContainsFunc(next, func(id int) bool { return slices.Contains(used, id) })
}

func (r *Registry) startDemandReplica(s *session, now time.Time, afterWake string) bool {
	models := slices.Collect(maps.Keys(r.demand))
	slices.SortFunc(models, func(a, b string) int {
		return cmp.Or(cmp.Compare(r.demand[b].replicaValue(now, r.planner.cycle), r.demand[a].replicaValue(now, r.planner.cycle)), cmp.Compare(a, b))
	})
	for _, model := range models {
		p := r.replicaPlan(s, model, now)
		if p == nil {
			continue
		}
		if !s.actions[r.replicaCommand(p)] {
			continue
		}
		if afterWake != "" {
			if !s.independentWake(afterWake, p) {
				continue
			}
			// Do not attach this reservation to the cached placement.
			plan := *p
			plan.afterWake = afterWake
			p = &plan
		}
		r.startReplica(s, p)
		return true
	}
	return false
}
func (r *Registry) replicaCommand(p *coldProposal) string {
	if p.action == "add_lane" && r.coldApply {
		return "apply_lanes"
	}
	return p.action
}
func (r *Registry) startReplica(s *session, p *coldProposal) {
	s.extra = p
	s.cold = p
	go r.runCold(s, p)
}
func (r *Registry) stillWantsReplica(s *session, p *coldProposal) bool {
	if r.planner.mode == "simple" {
		return s.extra == p && r.stillWantsSimple(s, p)
	}
	if p.afterWake != "" && (len(r.warmQueue) > 0 || !s.independentWake(p.afterWake, p)) {
		return false
	}
	return s.extra == p && s.recheckLoad(p, r.replicaPlan(s, p.model, time.Now()))
}
