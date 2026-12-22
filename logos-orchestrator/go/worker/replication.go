package worker

import (
	"cmp"
	"maps"
	"slices"
	"time"
)

// A speculative replica can consume reported free capacity only. Queued work
// needing its first lane, including work on another model, takes precedence.
func (r *Registry) replicaPlan(s *session, model string, now time.Time) *coldProposal {
	if r.benchmarkHeldLocked(s.Provider, model, "") || r.planner.mode == "simple" || !r.canPlan(s) || s.residency.mutating() || now.Before(r.coldCooldown[coldKey{s.Provider, model}]) || !slices.Contains(s.Capabilities, model) || r.demand[model].value(now, r.planner.cycle) < 0.5 {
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
		if session != s && session.cold != nil && session.cold.model == model {
			return nil
		}
		for _, l := range session.warm.lanes {
			if l.model == model {
				loaded++
				pressure += max(session.warm.active[l.id], int(l.waiting+l.running))
			}
		}
	}
	if loaded == 0 {
		p := s.coldPlan(model)
		if p != nil && (p.action == "wake_lane" || r.demand[model].value(now, r.planner.cycle) >= 1) {
			return p
		}
		return nil
	}
	if !r.planner.replicate || r.demand[model].value(now, r.planner.cycle) < 2 {
		return nil
	}
	pressure += len(r.warmQueue[model])
	for _, l := range s.residency.rows {
		if l.Model == model && l.Sleep == "sleeping" && pressure < 4 {
			return nil
		}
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
	used, ok := gpuSelector(cmp.Or(a.Occupied, a.Effective, a.GPUs))
	if !ok || len(used) == 0 {
		return false
	}
	next, ok := gpuSelector(cmp.Or(b.Occupied, b.Effective, b.GPUs))
	return ok && len(next) > 0 && !slices.ContainsFunc(next, func(id int) bool { return slices.Contains(used, id) })
}

func (r *Registry) startDemandReplica(s *session, now time.Time, afterWake string) bool {
	models := slices.Collect(maps.Keys(r.demand))
	slices.SortFunc(models, func(a, b string) int {
		return cmp.Or(cmp.Compare(r.demand[b].value(now, r.planner.cycle), r.demand[a].value(now, r.planner.cycle)), cmp.Compare(a, b))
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
