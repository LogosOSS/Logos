package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

type operatorLaneInput struct {
	Provider *int64  `json:"provider_id"`
	Lane     *string `json:"lane_id"`
}

func (o Operations) laneCall(w http.ResponseWriter, r *http.Request, action string) {
	var in operatorLaneInput
	if !o.read(w, r, &in) {
		return
	}
	if in.Provider == nil || in.Lane == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid lane request"})
		return
	}
	id, lane := *in.Provider, *in.Lane
	s, ok := o.opSession(id)
	if !ok {
		opError(w, 503, "Worker not connected")
		return
	}
	if action == "restart" {
		o.restartLane(w, r, s, lane, 30*time.Second, 100*time.Second)
		return
	}
	o.Registry.mu.Lock()
	if o.Registry.benchmarkLaneHeld(s, lane) {
		o.Registry.mu.Unlock()
		opError(w, 502, "The lane is reserved for benchmarks")
		return
	}
	reported := s.HasStatus
	l, exists := s.residency.lane(lane)
	runtime := s.Runtime
	o.Registry.mu.Unlock()
	if action == "sleep_lane" || action == "drain" {
		if !reported {
			opError(w, 503, "Worker has not sent its first status yet")
			return
		}
		if !exists {
			opError(w, 404, fmt.Sprintf("Lane '%s' not found on this worker", lane))
			return
		}
	}
	if action == "sleep_lane" && l.Sleep == "unsupported" {
		writeJSON(w, 409, map[string]string{"detail": "Lane does not support sleep mode; its model is configured without enable_sleep_mode."})
		return
	}
	holds, e := o.Store.LaneHolds(r.Context(), id)
	if e != nil {
		opError(w, 503, "Could not read benchmark reservations")
		return
	}
	if reason := mutationHeld(holds, runtime, action, laneRequest{Lane: &lane}); reason != "" {
		opError(w, 502, reason)
		return
	}
	if action == "drain" {
		code, msg := o.drain(r.Context(), s, lane)
		writeJSON(w, code, msg)
		return
	}
	timeout := 120 * time.Second
	if action == "delete_lane" {
		timeout = 30 * time.Second
	}
	ctx, stop := context.WithTimeout(r.Context(), timeout)
	defer stop()
	var reply Frame
	if action == "delete_lane" {
		reply, e = o.unload(ctx, s, lane, nil)
	} else {
		params := map[string]any{"lane_id": lane}
		if action == "sleep_lane" {
			params["level"], params["mode"] = 1, "wait"
		}
		reply, e = o.Registry.commandGuarded(ctx, id, action, params, s, func() bool { return !o.Registry.benchmarkLaneHeld(s, lane) })
	}
	o.commandResponse(w, reply, e)
}
func (r *Registry) benchmarkLaneHeld(s *session, id string) bool {
	l, ok := s.residency.lane(id)
	return r.benchmarkHeldLocked(s.Provider, l.Model, id) || !ok && r.benchmarkHeldLocked(s.Provider, "", "")
}
func (o Operations) commandResponse(w http.ResponseWriter, f Frame, e error) {
	if errors.Is(e, ErrOffline) || errors.Is(e, ErrStale) {
		opError(w, 503, "Worker not connected")
		return
	}
	if errors.Is(e, context.DeadlineExceeded) {
		opError(w, 503, "Command timeout waiting for worker response")
		return
	}
	if errors.Is(e, errRestoreUnavailable) {
		opError(w, 503, e.Error())
		return
	}
	if e != nil {
		opError(w, 502, e.Error())
		return
	}
	if !f.Success {
		opError(w, 502, f.Error)
		return
	}
	if len(f.Result) == 0 {
		f.Result = []byte("{}")
	}
	writeJSON(w, 200, f.Result)
}
func (r *Registry) changeLocked() <-chan struct{} {
	if r.warmChanged == nil {
		r.warmChanged = make(chan struct{})
	}
	return r.warmChanged
}
func (o Operations) drain(ctx context.Context, s *session, id string) (int, map[string]any) {
	r := o.Registry
	failed := func(code int, msg string) (int, map[string]any) { return code, map[string]any{"error": msg} }
	if r.coldDisabled || r.ColdGuards == nil {
		return 503, map[string]any{"detail": "Capacity planner not ready"}
	}
	ctx, stop := context.WithTimeout(ctx, 115*time.Second)
	defer stop()
	strict, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	action := &residencyAction{lane: id, command: "drain"}
	for {
		r.mu.Lock()
		if r.sessions[s.Provider] != s {
			r.mu.Unlock()
			return failed(502, "Worker disconnected during drain")
		}
		if !s.residency.mutating() && s.cold == nil {
			s.residency.action = action
			s.residency.draining = true
			r.wakeScheduler()
			r.mu.Unlock()
			break
		}
		changed := r.changeLocked()
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return failed(409, "Lane did not drain before the deadline")
		case <-s.life.Done():
			return failed(502, "Worker disconnected during drain")
		case <-changed:
		}
	}
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.residency.action == action {
			s.residency.action = nil
			s.residency.draining = false
			r.wakeScheduler()
		}
	}()
	var cmd string
	var at int
	for {
		r.mu.Lock()
		l, ok := s.residency.lane(id)
		online := r.sessions[s.Provider] == s
		idle := ok && !busyLane(s, l)
		changed := r.changeLocked()
		if idle {
			cmd = "sleep_lane"
			if l.Sleep == "unsupported" || !canSleep(s, l, 1) {
				cmd = "delete_lane"
			}
		}
		r.mu.Unlock()
		if !online {
			return failed(502, "Worker disconnected during drain")
		}
		if !ok {
			return 200, map[string]any{"status": "unloaded", "lane_id": id, "reason": "the lane was removed while draining"}
		}
		if idle {
			break
		}
		select {
		case <-strict.Done():
			return failed(409, fmt.Sprintf("Lane %s did not drain within 60s; its requests keep running and the lane keeps serving.", id))
		case <-s.life.Done():
			return failed(502, "Worker disconnected during drain")
		case <-changed:
		}
	}
	holds, e := o.Store.LaneHolds(ctx, s.Provider)
	r.mu.Lock()
	runtime := s.Runtime
	r.mu.Unlock()
	if e != nil {
		return failed(503, "Could not read benchmark reservations")
	}
	if reason := mutationHeld(holds, runtime, cmd, laneRequest{Lane: &id}); reason != "" {
		return failed(502, reason)
	}
	check := func() bool {
		l, exists := s.residency.lane(id)
		at = s.statuses
		return !r.benchmarkLaneHeld(s, id) && exists && l.Transition == "" && !busyLane(s, l) && (cmd != "sleep_lane" || canSleep(s, l, 1))
	}
	var result Frame
	if cmd == "delete_lane" {
		result, e = o.unload(ctx, s, id, check)
	} else {
		result, e = r.commandGuarded(ctx, s.Provider, cmd, map[string]any{"lane_id": id, "level": 1}, s, check)
	}
	if e != nil || !result.Success {
		return failed(502, "Worker did not complete drain of lane "+id)
	}
	for {
		r.mu.Lock()
		l, exists := s.residency.lane(id)
		fresh := s.statuses > at
		online := r.sessions[s.Provider] == s
		changed := r.changeLocked()
		r.mu.Unlock()
		if !online {
			return failed(502, "Worker disconnected during drain")
		}
		if fresh && !exists {
			return 200, map[string]any{"status": "unloaded", "lane_id": id, "reason": "insufficient host memory or unsupported sleep mode"}
		}
		if fresh && l.Sleep == "sleeping" {
			return 200, map[string]any{"status": "slept", "lane_id": id}
		}
		select {
		case <-ctx.Done():
			return failed(502, "Worker did not confirm drain of lane "+id)
		case <-s.life.Done():
			return failed(502, "Worker disconnected during drain")
		case <-changed:
		}
	}
}
