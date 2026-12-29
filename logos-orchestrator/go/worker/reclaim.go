package worker

import (
	"cmp"
	"context"
	"errors"
	"log"
	"reflect"
	"slices"
	"time"
)

type victim struct {
	reclaimSeconds float64
	lane           coldLane
	gpus           []int
	age            time.Time
	score          float64
	busy           bool
}

// Model the whole change before sending its first command. Reported per-device
// memory bounds each step. After an acknowledgement, actual telemetry must
// confirm reclaimed capacity before any follow-on action is considered.
func (r *Registry) reclaim(s *session, target string, now time.Time, assumeWaiting bool) *residencyAction {
	if s.lockUpdates["*"].held || !slices.Contains(s.Capabilities, target) {
		return nil
	}
	if !slices.ContainsFunc(s.residency.rows, func(l coldLane) bool { return l.Model != target }) {
		return nil
	}
	if !assumeWaiting && !slices.ContainsFunc(r.warmQueue[target], func(w *warmWaiter) bool {
		return r.needsReclaim(s, target, w, now)
	}) {
		return nil
	}
	p := placementFor(s, target)
	if p == nil {
		return nil
	}
	victims := r.evictionCandidates(s, target, now, assumeWaiting)
	if len(victims) == 0 {
		return nil
	}
	if r.planner.eviction.replicasFirst {
		if spare := r.spareCopies(victims); len(spare) > 0 {
			if a, fit := r.tryReclaim(s, target, p, spare, now, assumeWaiting); fit {
				return a
			}
		}
	}
	a, _ := r.tryReclaim(s, target, p, victims, now, assumeWaiting)
	return a
}

// Prefer additional serving copies only if losing them is sufficient.
// The fallback starts again in global policy order with every lane intact.
func (r *Registry) spareCopies(victims []victim) []victim {
	counts := make(map[string]int)
	for _, peer := range r.sessions {
		if !r.canPlan(peer) {
			continue
		}
		for _, l := range peer.warm.lanes {
			if !peer.residency.blocked(l.id) {
				counts[l.model]++
			}
		}
	}
	var spare []victim
	for _, v := range victims {
		if counts[v.lane.Model] < 2 || !v.lane.serving() {
			continue
		}
		counts[v.lane.Model]--
		spare = append(spare, v)
	}
	return spare
}

func (r *Registry) evictionCandidates(s *session, target string, now time.Time, assumeWaiting bool) []victim {
	victims := make([]victim, 0, len(s.residency.rows))
	for _, l := range s.residency.rows {
		if l.Model == target || l.Model == "" || l.ID == "" || l.Cold || l.Transition != "" || l.VRAM <= 0 {
			continue
		}
		if l.State != "running" && l.State != "loaded" && l.State != "sleeping" {
			continue
		}
		if s.lockUpdates[l.ID].held || r.benchmarkHeldLocked(s.Provider, l.Model, l.ID) {
			continue
		}
		age := s.residency.ages[l.ID]
		if age == nil {
			continue
		}
		ids, ok := l.gpuIDs()
		if !ok || len(ids) == 0 {
			continue
		}
		busy := busyLane(s, l)
		q, _ := r.waitingOn(s.Provider, l.Model)
		score := r.evictionScore(s, l.Model, q, now)
		if !assumeWaiting && !r.canReclaim(s, l, target, now, q, busy) {
			continue
		}
		candidate := victim{lane: l, gpus: ids, age: age.lastUse, score: score, busy: busy}
		if assumeWaiting {
			candidate.reclaimSeconds = estimateDrain(l, s.warm.active[l.ID])
		}
		victims = append(victims, candidate)
	}
	slices.SortFunc(victims, func(a, b victim) int {
		// Prefer short drains when estimating. Live dispatch still uses
		// the configured demand and tenure rules.
		if a.reclaimSeconds != b.reclaimSeconds {
			return cmp.Compare(a.reclaimSeconds, b.reclaimSeconds)
		}
		if a.busy != b.busy {
			if a.busy {
				return 1
			}
			return -1
		}
		if r.planner.mode == "demand" {
			if c := cmp.Compare(a.score, b.score); c != 0 {
				return c
			}
		}
		return cmp.Or(a.age.Compare(b.age), cmp.Compare(a.lane.ID, b.lane.ID))
	})
	return victims
}

// A feasible plan can still fail the competition for demand. In that case
// do not retry by removing the last copy of another resident model.
func (r *Registry) tryReclaim(s *session, target string, p *placement, victims []victim, now time.Time, assumeWaiting bool) (*residencyAction, bool) {
	for _, allowDelete := range []bool{false, true} {
		summary := p.summary
		summary.Devices = slices.Clone(p.summary.Devices)
		rows := slices.Clone(s.residency.rows)
		var selected []reclaimStep
		var sleepMB float64
		for _, v := range victims {
			l := v.lane
			cmd := "sleep_lane"
			freed := l.VRAM - s.residency.profiles[l.Model].Residual
			available, required, known := s.sleepBudget(l, 1)
			if !l.SleepEnabled || l.Sleep == "sleeping" || known && available < required+sleepMB || allowDelete {
				if !allowDelete || l.Static || !assumeWaiting && !r.mayStopIdle(s, v, target, now) {
					continue
				}
				cmd = "delete_lane"
				freed = l.VRAM
			}
			if freed <= 0 || !s.actions[cmd] && !(cmd == "delete_lane" && r.coldApply && s.actions["apply_lanes"]) {
				continue
			}
			step := reclaimStep{gpus: v.gpus, score: v.score, releasePerGPU: freed / float64(len(v.gpus))}
			summary.creditStep(step)
			if cmd == "delete_lane" {
				rows = slices.DeleteFunc(rows, func(row coldLane) bool { return row.ID == l.ID })
			} else {
				// Budget each offload alongside the target, keeping one margin
				// for the host. A fresh report confirms each actual transfer.
				sleepMB += required - hostMarginMB
				for i := range rows {
					if rows[i].ID == l.ID {
						rows[i].Sleep = "sleeping"
						rows[i].State = "sleeping"
					}
				}
			}
			a := residencyAction{model: l.Model, lane: l.ID, target: target, command: cmd, level: 1, reclaimSeconds: v.reclaimSeconds}
			if !assumeWaiting && (v.busy || s.residency.committedDrain(l, target)) {
				a.drainLoadedAt = s.residency.ages[l.ID].loaded
			}
			step.action = a
			selected = append(selected, step)
			plan := availablePlacement(s.Runtime, summary, rows, target, p.profile, p.mem, false)
			if plan != nil && hostFits(s.Runtime, plan.hostMB+sleepMB, summary.restoreHostMB()+s.pendingHost(target)) {
				if !assumeWaiting && r.planner.mode == "demand" && !r.canLoadAfterReclaim(s, plan, now) {
					return nil, true
				}
				// Bind the guard and final recheck to the exact post-reclaim
				// placement, including collision suffixes and wake targets.
				next := r.selectReclaim(s, selected, plan, p, now, assumeWaiting)
				if next != nil {
					next.targetLane, next.targetCommand = plan.lane, plan.action
				}
				return next, true
			}
		}
	}
	return nil, false
}

// Check the exact post-release lane, including the suffix selected by
// placement. Eligibility on another lane cannot justify this eviction.
func (r *Registry) canLoadAfterReclaim(s *session, plan *coldProposal, now time.Time) bool {
	if !s.actions[r.replicaCommand(plan)] || now.Before(r.coldCooldown[coldKey{s.Provider, plan.model}]) {
		return false
	}
	for _, w := range r.warmQueue[plan.model] {
		if r.benchmarkAllows(s, plan.model, plan.lane, benchmarkPermit(w.ctx)) && r.needsReclaim(s, plan.model, w, now) {
			return true
		}
	}
	return false
}

type reclaimStep struct {
	releasePerGPU float64
	action        residencyAction
	gpus          []int
	score         float64
}

// A wake must use its existing placement. An earlier candidate may
// free memory on a GPU that the selected sleeping lane cannot use.
func (s *residencyState) firstReclaim(selected []reclaimStep, plan *coldProposal) *residencyAction {
	matched := s.placementSteps(selected, plan)
	if len(matched) == 0 {
		return nil
	}
	return &matched[0].action
}

func (r *Registry) beginResidency(s *session, a *residencyAction) {
	s.residency.action = a
	r.wakeScheduler()
	go r.runResidency(s, a)
}

func (r *Registry) needResidency(s *session, a *residencyAction) bool {
	if s.lockUpdates["*"].held || s.lockUpdates[a.lane].held {
		return false
	}
	if !r.canPlan(s) || s.residency.action != a || (s.cold != nil && !s.residency.waitingForIdle) || r.benchmarkHeldLocked(s.Provider, a.model, a.lane) {
		return false
	}
	l, ok := s.residency.lane(a.lane)
	if !ok || l.Model != a.model || l.Transition != "" || l.Cold {
		return false
	}
	// A full request or a lock update can arrive while a guard is
	// pending. Recheck the timer, sleep level and host RAM before
	// sending either an idle sleep or its low-memory fallback.
	if a.target == "" {
		current := r.idleSleep(s, time.Now())
		return current != nil && *current == *a
	}
	waiting, _ := r.waitingOn(s.Provider, a.target)
	if waiting == 0 || s.residency.followupDelete == a && !r.waitedForReload(s, a.target, l, time.Now()) {
		return false
	}
	queued, _ := r.waitingOn(s.Provider, a.model)
	if a.drainLoadedAt.IsZero() {
		// A booking may arrive while the admission guard is outside the lock.
		// An idle proposal has no authority to drain a newly busy lane.
		if queued > 0 && a.command == "sleep_lane" && r.planner.eviction.v2 && !busyLane(s, l) {
			current := r.reclaim(s, a.target, time.Now(), false)
			return current != nil && *current == *a
		}
		return queued == 0 && !busyLane(s, l)
	}
	// A restart under the same lane ID invalidates a drain decision.
	age := s.residency.ages[a.lane]
	if age == nil || age.loaded != a.drainLoadedAt {
		return false
	}
	return s.residency.draining || s.canDrainFor(l, queued, waiting)
}

// A confirmed release can be one of several steps for the same queued
// placement. Recheck demand and feasibility on the latest status before
// the next action. Reuse normal admission when the target already fits.
func (r *Registry) continuePlacement(s *session, completed *residencyAction, freed bool) {
	target := completed.target
	if s.restorePending || s.cold != nil || s.residency.mutating() || !r.canPlan(s) || !r.hasWaitingRequest(target, s.Provider) {
		return
	}
	if s.requestPlan(target) != nil {
		r.dispatchWarm(target)
		return
	}
	// The sleep flag can precede updated memory gauges. Wait for the
	// periodic planner rather than displacing another lane on stale data.
	if !freed {
		return
	}
	now := time.Now()
	next := r.reclaim(s, target, now, false)
	if next == nil || next.lane == completed.lane {
		return
	}
	// Another full unload normally waits for the planner to compare all
	// targets again. Keep making progress on a persistently blocked load.
	if next.command == "delete_lane" {
		if !next.drainLoadedAt.IsZero() || next.lane != completed.nextLane || next.model != completed.nextModel {
			return
		}
		lane, ok := s.residency.lane(next.lane)
		if !ok || !r.waitedForReload(s, target, lane, now) {
			return
		}
		s.residency.followupDelete = next
	}
	r.beginResidency(s, next)
}

func (r *Registry) runResidency(s *session, a *residencyAction) {
	budget, drainBudget := 115*time.Second, 60*time.Second
	if !a.drainLoadedAt.IsZero() {
		budget = max(drainBudget, r.StreamTimeout)
		drainBudget = budget
	}
	ctx, cancel := context.WithTimeout(s.life, budget)
	defer cancel()
	success := false
	var before *vramSnapshot
	var victimMB float64
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.residency.action != a {
			return
		}
		wasFollowup := s.residency.followupDelete == a
		s.residency.action = nil
		s.residency.followupDelete = nil
		s.residency.draining = false
		s.residency.waitingForIdle = false
		if !success {
			if s.residency.retry == nil {
				s.residency.retry = map[string]time.Time{}
			}
			s.residency.retry[a.lane] = time.Now().Add(r.coldWakeDelay)
		} else if a.target != "" && r.planner.mode == "demand" {
			after := s.warm.vram
			freed := before != nil && before.measured && after != nil && after.measured && after.freeMB > before.freeMB
			if a.command == "sleep_lane" {
				l, ok := s.residency.lane(a.lane)
				freed = freed && ok && l.Model == a.model && l.Sleep == "sleeping" && l.VRAM > 0 && l.VRAM < victimMB
			}
			// A lagging gauge can make each new plan appear to need one
			// more victim. Admit a ready target, but never chain full stops.
			r.continuePlacement(s, a, freed && !wasFollowup)
		}
		r.wakeScheduler()
	}()
	if !r.allowedResidency(ctx, s, a) {
		return
	}
	r.mu.Lock()
	if !r.needResidency(s, a) {
		r.mu.Unlock()
		return
	}
	s.residency.draining = true
	s.residency.waitingForIdle = !a.drainLoadedAt.IsZero()
	r.wakeScheduler()
	r.mu.Unlock()
	drain, stop := context.WithTimeout(ctx, drainBudget)
	defer stop()
	for {
		r.mu.Lock()
		l, exists := s.residency.lane(a.lane)
		needed := r.needResidency(s, a)
		// Stop admitting independent wakes before releasing the lock for
		// the final guard. Wait for any wake already reserved to settle.
		idle := exists && !busyLane(s, l) && s.cold == nil
		if idle {
			s.residency.waitingForIdle = false
		}
		if r.warmChanged == nil {
			r.warmChanged = make(chan struct{})
		}
		changed := r.warmChanged
		r.mu.Unlock()
		if !exists || !needed {
			return
		}
		if idle {
			break
		}
		select {
		case <-drain.Done():
			return
		case <-changed:
		}
	}
	if !r.allowedResidency(ctx, s, a) {
		return
	}
	action := a.command
	params := map[string]any{"lane_id": a.lane}
	if action == "sleep_lane" {
		params["level"] = a.level
	}
	if action == "delete_lane" && r.coldApply {
		action = "apply_lanes"
		r.mu.Lock()
		rows, ok := s.desiredLaneSet(a.lane, nil)
		r.mu.Unlock()
		if !ok {
			return
		}
		params = map[string]any{"lanes": rows}
	}
	var dispatchedAt int
	reply, err := r.commandGuarded(ctx, s.Provider, action, params, s, func() bool {
		l, ok := s.residency.lane(a.lane)
		if !ok || l.Model != a.model || busyLane(s, l) || l.Transition != "" || l.Cold || !r.needResidency(s, a) {
			return false
		}
		dispatchedAt = s.statuses
		before, victimMB = s.warm.vram, l.VRAM
		if a.target != "" {
			current := r.reclaim(s, a.target, time.Now(), false)
			if s.requestPlan(a.target) != nil || current == nil || *current != *a {
				return false
			}
		}
		if action == "sleep_lane" {
			return l.SleepEnabled && canSleep(s, l, a.level)
		}
		if action == "apply_lanes" {
			rows, valid := s.desiredLaneSet(a.lane, nil)
			return valid && reflect.DeepEqual(rows, params["lanes"])
		}
		return true
	})
	if err != nil || !reply.Success {
		if !errors.Is(err, errColdSuperseded) {
			log.Printf("worker %d %s %s failed: %v %s", s.Provider, action, a.lane, err, reply.Error)
		}
		return
	}
	for {
		r.mu.Lock()
		l, exists := s.residency.lane(a.lane)
		confirmed := s.statuses > dispatchedAt && (a.command == "delete_lane" && !exists || a.command == "sleep_lane" && exists && l.Model == a.model && l.Sleep == "sleeping")
		if confirmed && a.command == "sleep_lane" {
			if age := s.residency.ages[l.ID]; age != nil {
				age.level = a.level
			}
		}
		if r.warmChanged == nil {
			r.warmChanged = make(chan struct{})
		}
		changed := r.warmChanged
		r.mu.Unlock()
		if confirmed {
			if r.metrics != nil {
				action := "stop"
				if a.command == "sleep_lane" {
					action = "sleep"
				}
				r.metrics.actions.WithLabelValues(action).Inc()
			}
			success = true
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func (r *Registry) allowedResidency(ctx context.Context, s *session, a *residencyAction) bool {
	allowed, err := r.ColdGuards.ColdAllowed(ctx, s.Provider, a.model, a.lane, r.coldApply && a.command == "delete_lane")
	if err != nil || !allowed {
		return false
	}
	if a.target != "" {
		if a.targetLane == "" {
			return false
		}
		allowed, err = r.targetAllowed(ctx, s, a.target, a.targetLane, a.targetCommand)
		if err != nil || !allowed {
			return false
		}
	}

	return true
}
