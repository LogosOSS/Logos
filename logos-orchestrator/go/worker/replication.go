package worker

import (
	"cmp"
	"maps"
	"reflect"
	"slices"
	"time"
)

// A speculative replica can consume reported free capacity only. Queued work
// needing its first lane, including work on another model, takes precedence.
func (r *Registry) replicaPlan(s *session, model string, now time.Time) *coldProposal {
	if r.benchmarkHeldLocked(s.Provider, model, "") || r.planner.mode == "simple" || !r.canPlan(s) || s.residency.action != nil || now.Before(r.coldCooldown[coldKey{s.Provider, model}]) || !slices.Contains(s.Capabilities, model) || r.demand[model].value(now, r.planner.cycle) < 0.5 {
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
	return s.extra == p && reflect.DeepEqual(r.replicaPlan(s, p.model, time.Now()), p)
}
