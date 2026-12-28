package worker

import (
	"context"
	"fmt"
	"strings"
)

const (
	hostRAMPressure = "host-ram-pressure"
	sleepConflict   = "sleep-conflict"
)

// Both admin APIs can request sleep directly, including forced sleep.
// Reserve the worker while vLLM drains and until a status reflects the
// transfer. Only an explicit drain authorizes unloading on memory pressure.
func (r *Registry) adminLaneCommand(ctx context.Context, s *session, action string, params map[string]any, allow func() bool) (Frame, error) {
	if action != "sleep_lane" {
		return r.commandGuarded(ctx, s.Provider, action, params, s, allow)
	}
	id, _ := params["lane_id"].(string)
	id = strings.NewReplacer("/", "_", ":", "_").Replace(strings.TrimSpace(id))
	level, _ := params["level"].(int)
	var held *residencyAction
	var refusal Frame
	beforeWrite := func() error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sessions[s.Provider] != s {
			return ErrOffline
		}
		if !allow() {
			return errColdSuperseded
		}
		l, ok := s.residency.lane(id)
		if !ok || l.Transition != "" || s.residency.mutating() || s.cold != nil || s.calibrating {
			refusal = Frame{Reason: sleepConflict, Error: "Lane unavailable or worker changing lanes. Retry after the next worker update."}
			return errColdSuperseded
		}
		if available, required, known := s.sleepBudget(l, level); known && available < required {
			refusal = Frame{Reason: hostRAMPressure, Error: fmt.Sprintf("Not enough host RAM to sleep this lane. %.0f MiB required including the safety margin, %.0f MiB available after reservations. Unload the lane to free its GPU.", required, available)}
			return errColdSuperseded
		}
		held = &residencyAction{model: l.Model, lane: id, command: action, level: level}
		s.residency.action = held
		s.residency.draining = true
		r.wakeScheduler()
		return nil
	}
	reply, err := r.issueCommand(ctx, ctx, s.Provider, action, params, s, commandHooks{allow: allow, beforeWrite: beforeWrite})
	if refusal.Reason != "" {
		return refusal, nil
	}
	if held != nil {
		if reply.Success {
			go func() {
				r.awaitLaneStatus(s, id, reply)
				r.endDrain(s, held)
			}()
		} else {
			r.endDrain(s, held)
		}
	}
	return reply, err
}
