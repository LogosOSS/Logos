package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"reflect"
	"slices"
	"time"
)

type victim struct {
	lane          coldLane
	gpus          []int
	age           time.Time
	score         float64
	replica, busy bool
}

// Model the whole change before sending its first command. Reported per-device
// memory bounds each step. After an acknowledgement, actual telemetry must
// confirm reclaimed capacity before any follow-on action is considered.
func (r *Registry) reclaim(s *session, target string, now time.Time, assumeWaiting bool) *residencyAction {
	if !slices.Contains(s.Capabilities, target) || !slices.ContainsFunc(s.residency.rows, func(l coldLane) bool { return l.Model != target }) {
		return nil
	}
	p := s.residency.profiles[target]
	if p.Engine != "vllm" || p.Source != "calibrated" {
		return nil
	}
	if !assumeWaiting && !slices.ContainsFunc(r.warmQueue[target], func(w *warmWaiter) bool {
		return r.needsReclaim(s, target, w, now)
	}) {
		return nil
	}
	var dev coldDevices
	if json.Unmarshal(s.Runtime["devices"], &dev) != nil || dev.Mode != "nvidia" {
		return nil
	}
	victims := make([]victim, 0, len(s.residency.rows))
	for _, l := range s.residency.rows {
		if r.benchmarkHeldLocked(s.Provider, l.Model, l.ID) || l.Model == target || l.Model == "" || l.ID == "" || l.Cold || l.Transition != "" || l.VRAM <= 0 || (l.State != "running" && l.State != "loaded" && l.State != "sleeping") {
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
		score := r.demand[l.Model].value(now, r.planner.cycle) + float64(q)*0.5
		if !assumeWaiting && !r.canReclaim(s, l, target, now, q, busy) {
			continue
		}
		replica := false
		for _, peer := range r.sessions {
			if !r.canPlan(peer) {
				continue
			}
			if slices.ContainsFunc(peer.warm.lanes, func(other warmLane) bool {
				return other.model == l.Model && (other.id != l.ID || peer != s) && !peer.residency.blocked(other.id)
			}) {
				replica = true
				break
			}
		}
		victims = append(victims, victim{l, ids, age.lastUse, score, replica, busy})
	}
	slices.SortFunc(victims, func(a, b victim) int {
		if a.busy != b.busy {
			if a.busy {
				return 1
			}
			return -1
		}
		if a.replica != b.replica {
			if a.replica {
				return -1
			}
			return 1
		}
		if r.planner.mode == "demand" {
			if c := cmp.Compare(a.score, b.score); c != 0 {
				return c
			}
		}
		return cmp.Or(a.age.Compare(b.age), cmp.Compare(a.lane.ID, b.lane.ID))
	})
	for _, allowDelete := range []bool{false, true} {
		summary := dev
		summary.Devices = slices.Clone(dev.Devices)
		rows := slices.Clone(s.residency.rows)
		var selected []reclaimStep
		for _, v := range victims {
			l := v.lane
			cmd := "sleep_lane"
			freed := l.VRAM - s.residency.profiles[l.Model].Residual
			if !l.SleepEnabled || l.Sleep == "sleeping" || !canSleep(s, l, 1) || allowDelete {
				if !allowDelete || l.Static {
					continue
				}
				cmd = "delete_lane"
				freed = l.VRAM
			}
			if freed <= 0 || !s.actions[cmd] && !(cmd == "delete_lane" && r.coldApply && s.actions["apply_lanes"]) {
				continue
			}
			for i := range summary.Devices {
				d := &summary.Devices[i]
				if slices.Contains(v.gpus, d.Extra.Index) {
					add := min(freed/float64(len(v.gpus)), max(0, d.Total-d.Free))
					d.Free += add
					summary.Free += add
				}
			}
			if cmd == "delete_lane" {
				rows = slices.DeleteFunc(rows, func(row coldLane) bool { return row.ID == l.ID })
			} else {
				for i := range rows {
					if rows[i].ID == l.ID {
						rows[i].Sleep = "sleeping"
						rows[i].State = "sleeping"
					}
				}
			}
			a := residencyAction{model: l.Model, lane: l.ID, target: target, command: cmd, level: 1}
			if v.busy || s.residency.committedDrain(l, target) {
				a.drainLoadedAt = s.residency.ages[l.ID].loaded
			}
			selected = append(selected, reclaimStep{a, v.gpus})
			rt := maps.Clone(s.Runtime)
			rt["lanes"], _ = json.Marshal(rows)
			rt["devices"], _ = json.Marshal(summary)
			snap := s.Snapshot
			snap.Runtime = rt
			if plan := planCold(&session{Snapshot: snap}, target); plan != nil && hostFits(s.Runtime, plan.hostMB, s.pendingHost(target)) {
				// Bind the guard and final recheck to the exact post-reclaim
				// placement, including collision suffixes and wake targets.
				next := s.residency.firstReclaim(selected, plan)
				if next != nil {
					next.targetLane, next.targetCommand = plan.lane, plan.action
				}
				return next
			}
		}
	}
	return nil
}

type reclaimStep struct {
	action residencyAction
	gpus   []int
}

// A wake must use its existing placement. An earlier candidate may
// free memory on a GPU that the selected sleeping lane cannot use.
func (s *residencyState) firstReclaim(selected []reclaimStep, plan *coldProposal) *residencyAction {
	if plan.action != "wake_lane" {
		return &selected[0].action
	}
	lane, ok := s.lane(plan.lane)
	if !ok {
		return nil
	}
	ids, ok := lane.gpuIDs()
	if !ok {
		return nil
	}
	for i, step := range selected {
		if ids == nil || slices.ContainsFunc(step.gpus, func(id int) bool { return slices.Contains(ids, id) }) {
			return &selected[i].action
		}
	}
	return nil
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
	// pending. Recheck the idle timer and sleep level under the mutex.
	if a.target == "" && a.command == "sleep_lane" {
		current := r.idleSleep(s, time.Now())
		return current != nil && *current == *a
	}
	var waiting int
	if a.target != "" {
		waiting, _ = r.waitingOn(s.Provider, a.target)
		if waiting == 0 {
			return false
		}
	}
	queued, _ := r.waitingOn(s.Provider, a.model)
	if a.drainLoadedAt.IsZero() {
		// A booking may arrive while the admission guard is outside the lock.
		// An idle proposal has no authority to drain a newly busy lane.
		return queued == 0 && !busyLane(s, l)
	}
	// A restart under the same lane ID invalidates a drain decision.
	age := s.residency.ages[a.lane]
	if age == nil || age.loaded != a.drainLoadedAt {
		return false
	}
	return s.residency.draining || s.canDrainFor(l, queued, waiting)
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
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.residency.action != a {
			return
		}
		s.residency.action = nil
		s.residency.draining = false
		s.residency.waitingForIdle = false
		if !success {
			if s.residency.retry == nil {
				s.residency.retry = map[string]time.Time{}
			}
			s.residency.retry[a.lane] = time.Now().Add(r.coldWakeDelay)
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
		if a.target != "" {
			current := r.reclaim(s, a.target, time.Now(), false)
			if s.coldPlan(a.target) != nil || current == nil || *current != *a {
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
