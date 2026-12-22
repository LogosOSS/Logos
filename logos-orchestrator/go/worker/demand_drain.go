package worker

import (
	"slices"
	"time"
)

// Capture the initial placement before a load can turn cold waiters into
// ordinary warm waiters. Waking a sleeping model is not a cold load.
func (r *Registry) coldAtQueue(model string, w *warmWaiter) bool {
	permit := benchmarkPermit(w.ctx)
	if len(w.providers) > 1 && permit == nil {
		return r.coldQueuePrediction(model, w)
	}
	cold := false
	for _, id := range w.providers {
		s, err := r.active(id)
		if err != nil || !r.canPlan(s) || !r.benchmarkAllows(s, model, "", permit) || !slices.Contains(s.Capabilities, model) {
			continue
		}
		for _, lane := range s.residency.rows {
			if lane.Model == model && (lane.serving() || lane.Sleep == "sleeping") && r.benchmarkAllows(s, model, lane.ID, permit) {
				return false
			}
		}
		cold = true
	}
	return cold
}

func (r *Registry) laneTenure(id int64, model string) time.Duration {
	for _, w := range r.warmQueue[model] {
		if w.coldAtQueue && w.ctx.Err() == nil && slices.Contains(w.providers, id) {
			return r.planner.coldTenure
		}
	}
	return r.planner.tenure
}

// Count scheduler and engine queues plus active work on sibling lanes.
// In-flight requests on the actual victim finish before the command.
func (s *session) canDrainFor(l coldLane, queued, targetQueue int) bool {
	if targetQueue < 2 {
		return false
	}
	for _, row := range s.residency.rows {
		if row.Model == l.Model {
			queued += int(signalNumber(row.Backend.Waiting))
			if row.ID != l.ID {
				queued += int(signalNumber(row.Active))
			}
		}
	}
	return targetQueue > queued
}

// Once a drain has suspended admission, demand may decay and the lane
// becomes idle. Keep that decision until the target queue disappears.
// The command still requires a fresh feasibility check and zero active leases.
func (s *residencyState) committedDrain(l coldLane, target string) bool {
	a := s.action
	return s.draining && a != nil && !a.drainLoadedAt.IsZero() &&
		a.target == target && a.lane == l.ID && a.model == l.Model
}

func (r *Registry) canReclaim(s *session, l coldLane, target string, now time.Time, queued int, busy bool) bool {
	if now.Before(s.residency.retry[l.ID]) {
		return false
	}
	if s.residency.committedDrain(l, target) {
		return true
	}
	elapsed := now.Sub(s.residency.ages[l.ID].loaded)
	if !busy {
		if !r.planner.eviction.v2 && s.evictionDepth(l.Model, queued) > 0 {
			return false
		}
		return elapsed >= r.laneTenure(s.Provider, l.Model)
	}
	if r.planner.mode == "simple" || r.demand[target].value(now, r.planner.cycle) < 3 || elapsed < r.laneTenure(s.Provider, l.Model) {
		return false
	}
	// The demand floor filters isolated bursts. Compare live queues to
	// decide which model should receive the busy lane next.
	waiting, _ := r.waitingOn(s.Provider, target)
	return s.canDrainFor(l, queued, waiting)
}
