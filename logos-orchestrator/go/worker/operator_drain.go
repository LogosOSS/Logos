package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

const (
	unsupportedSleepReason = "the lane's backend does not support sleep mode"
	escalatedSleepReason   = "the executor escalated the sleep to a full unload (host RAM headroom)"
)

// Wait for the planner to finish, then close just this lane to new bookings.
func (r *Registry) beginDrain(ctx context.Context, s *session, id string) (*residencyAction, error) {
	action := &residencyAction{lane: id, command: "drain"}
	for {
		r.mu.Lock()
		if r.sessions[s.Provider] != s {
			r.mu.Unlock()
			return nil, ErrOffline
		}
		if !s.residency.mutating() && s.cold == nil {
			s.residency.action = action
			s.residency.draining = true
			r.wakeScheduler()
			r.mu.Unlock()
			return action, nil
		}
		changed := r.changeLocked()
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-s.life.Done():
			return nil, ErrOffline
		case <-changed:
		}
	}

}

func (r *Registry) endDrain(s *session, action *residencyAction) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.residency.action == action {
		s.residency.action = nil
		s.residency.draining = false
		r.wakeScheduler()
	}
}

func drainFailure(code int, msg string) (int, map[string]any) {
	return code, map[string]any{"error": msg}
}

func (o Operations) drain(ctx context.Context, s *session, id string) (int, map[string]any) {
	r := o.Registry
	if r.coldDisabled || r.ColdGuards == nil {
		return 503, map[string]any{"detail": "Capacity planner not ready"}
	}
	ctx, stop := context.WithTimeout(ctx, 115*time.Second)
	defer stop()
	action, err := r.beginDrain(ctx, s, id)
	if errors.Is(err, ErrOffline) {
		return drainFailure(502, "Worker disconnected during drain")
	}
	if err != nil {
		return drainFailure(409, "Lane did not drain before the deadline")
	}
	defer r.endDrain(s, action)

	step := drainStep{id: id}
	return step.run(ctx, o, s)
}

func (step *drainStep) run(ctx context.Context, o Operations, s *session) (int, map[string]any) {
	r, id := o.Registry, step.id
	for attempt := 0; ; attempt++ {
		if code, body := step.waitIdle(ctx, r, s); code != 0 {
			return code, body
		}
		holds, e := o.Store.LaneHolds(ctx, s.Provider)
		r.mu.Lock()
		runtime := s.Runtime
		r.mu.Unlock()
		if e != nil {
			return drainFailure(503, "Could not read benchmark reservations")
		}
		if reason := mutationHeld(holds, runtime, step.command(), laneRequest{Lane: &id}); reason != "" {
			return drainFailure(502, reason)
		}
		result, e := step.dispatch(ctx, o, s, holds)
		// A late worker status can expose activity after a local lease
		// was released. Only repeat a preflight that sent no command.
		if errors.Is(e, errColdSuperseded) && attempt == 0 && step.lateActivity {
			continue
		}
		if e != nil || !result.Success {
			return drainFailure(502, cmp.Or(result.Error, "Worker did not complete drain of lane "+id))
		}
		return step.confirm(ctx, r, s)
	}
}

func (step *drainStep) waitIdle(ctx context.Context, r *Registry, s *session) (int, map[string]any) {
	// Both waits share the endpoint deadline, including the time spent
	// acquiring the planner lock. Only the initial timeout is a 409.
	strict, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	id := step.id
	terminal := step.target != nil
	for {
		r.mu.Lock()
		l, ok := s.residency.lane(id)
		online := r.sessions[s.Provider] == s
		idle := ok && !busyLane(s, l)
		changed := r.changeLocked()
		invalid := terminal && !step.current(r, s, l)
		if idle && !terminal && s.residency.ages[id] != nil {
			step.target = s.residency.ages[id]
			// Retain the selected model even when a status omits this lane.
			// A manual drain does not suspend replication on other workers.
			s.residency.action.manualDrainModel = l.Model
			step.loadedAt = step.target.loaded
			step.reason = s.drainUnloadReason(l)
		}
		r.mu.Unlock()
		switch {
		case !online:
			return drainFailure(502, "Worker disconnected during drain")
		case !ok:
			return 200, map[string]any{"status": "unloaded", "lane_id": id, "reason": "the lane was removed while the drain was in flight"}
		case invalid:
			return drainFailure(502, "Lane changed or became reserved during drain")
		case idle && terminal && l.Sleep == "sleeping":
			return 200, map[string]any{"status": "slept", "lane_id": id}
		case idle:
			return 0, nil
		}
		select {
		case <-strict.Done():
			if terminal {
				return drainFailure(502, "Lane became busy during drain and is still serving")
			}
			return drainFailure(409, fmt.Sprintf("Lane %s did not drain within 60s; its requests keep running and the lane keeps serving.", id))
		case <-s.life.Done():
			return drainFailure(502, "Worker disconnected during drain")
		case <-changed:
		}
	}
}

func (step *drainStep) confirm(ctx context.Context, r *Registry, s *session) (int, map[string]any) {
	id := step.id
	confirm, finish := context.WithTimeout(ctx, 30*time.Second)
	defer finish()
	for {
		r.mu.Lock()
		l, exists := s.residency.lane(id)
		fresh := s.statuses > step.at
		online := r.sessions[s.Provider] == s
		changed := r.changeLocked()
		r.mu.Unlock()
		if !online {
			return drainFailure(502, "Worker disconnected during drain")
		}
		if fresh && !exists {
			return 200, map[string]any{"status": "unloaded", "lane_id": id, "reason": cmp.Or(step.reason, escalatedSleepReason)}
		}
		if fresh && l.Sleep == "sleeping" {
			return 200, map[string]any{"status": "slept", "lane_id": id}
		}
		select {
		case <-confirm.Done():
			if fresh && l.serving() {
				return drainFailure(502, "Worker did not complete drain of lane "+id+". It is still awake and serving.")
			}
			return drainFailure(502, "Worker did not confirm drain of lane "+id)
		case <-s.life.Done():
			return drainFailure(502, "Worker disconnected during drain")
		case <-changed:
		}
	}
}

func sleepUnsupported(l coldLane) bool {
	return strings.EqualFold(strings.TrimSpace(l.Sleep), "unsupported")
}

// An operator drain budgets the full sleeping footprint up front.
// The last check before sending sleep only charges the additional
// memory above the lane's current measured host use.
func (s *session) drainUnloadReason(l coldLane) string {
	if sleepUnsupported(l) {
		return unsupportedSleepReason
	}
	l.Host = 0
	available, required, known := s.sleepBudget(l, 1)
	if known && available < required {
		return fmt.Sprintf("host RAM headroom too low (%.0fMB available < %.0fMB required)", available, required)
	}
	return ""
}

type drainStep struct {
	id, reason   string
	target       *laneAge
	loadedAt     time.Time
	lateActivity bool
	at           int
}

func (d *drainStep) command() string {
	if d.reason != "" {
		return "delete_lane"
	}
	return "sleep_lane"
}

// A lane keeps its age record across status updates. A replacement,
// including the same name reappearing after removal, gets a new record.
// Observing startup followed by readiness changes the load timestamp.
func (d *drainStep) current(r *Registry, s *session, l coldLane) bool {
	return d.target != nil && s.residency.ages[d.id] == d.target && d.target.loaded == d.loadedAt &&
		l.Model == d.target.model && l.Transition == "" && !r.benchmarkLaneHeld(s, d.id)
}

func (d *drainStep) ready(r *Registry, s *session) (coldLane, bool) {
	l, ok := s.residency.lane(d.id)
	if !ok || !d.current(r, s, l) || d.lateActivity && !l.serving() {
		return l, false
	}
	if busyLane(s, l) {
		d.lateActivity = true
		return l, false
	}
	d.at = s.statuses
	return l, true
}

func (d *drainStep) dispatch(ctx context.Context, o Operations, s *session, holds []LaneHold) (Frame, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r := o.Registry
	if d.reason == "" {
		params := map[string]any{"lane_id": d.id, "level": 1}
		result, err := r.commandGuarded(ctx, s.Provider, "sleep_lane", params, s, func() bool {
			l, ok := d.ready(r, s)
			if !ok {
				return false
			}
			if sleepUnsupported(l) {
				d.reason = unsupportedSleepReason
			} else if !canSleep(s, l, 1) {
				d.reason = escalatedSleepReason
			}
			return d.reason == ""
		})
		// A worker can detect pressure after waiting for idle. This specific
		// refusal guarantees that it never sent the engine a sleep request.
		if err == nil && !result.Success && result.Reason == hostRAMPressure {
			// Status may still show this sleep draining. Wait for the
			// refusal's revision before rechecking the lane for unload.
			r.awaitLaneStatus(ctx, s, d.id, result)
			d.reason = escalatedSleepReason
		} else if !errors.Is(err, errColdSuperseded) || d.reason == "" {
			return result, err
		}
	}
	if !r.coldApply {
		return o.unload(ctx, s, d.id, func() bool {
			_, ok := d.ready(r, s)
			return ok
		})
	}

	return d.replace(ctx, o, s, holds)
}

// A replacement touches the entire worker. Do not remove any lane
// during a benchmark or rebuild the layout from a stale snapshot.
func (d *drainStep) replace(ctx context.Context, o Operations, s *session, holds []LaneHold) (Frame, error) {
	r := o.Registry
	r.mu.Lock()
	rows, ok := s.desiredLaneSet(d.id, nil)
	blocked := !s.actions["apply_lanes"] || r.benchmarkHeldLocked(s.Provider, "", "")
	r.mu.Unlock()
	if !ok || blocked || len(holds) > 0 {
		return Frame{}, errColdSuperseded
	}
	return o.sendUnload(ctx, s, d.id, "apply_lanes", map[string]any{"lanes": rows}, func() bool {
		if _, ok := d.ready(r, s); !ok || r.benchmarkHeldLocked(s.Provider, "", "") {
			return false
		}
		current, valid := s.desiredLaneSet(d.id, nil)
		return valid && reflect.DeepEqual(current, rows)
	})
}
