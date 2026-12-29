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
	o.Registry.mu.Lock()
	s, err := o.Registry.active(id)
	if err != nil {
		o.Registry.mu.Unlock()
		laneConnectionError(w, action, err)
		return
	}
	if action == "restart" {
		o.Registry.mu.Unlock()
		o.restartLane(w, r, s, lane, 30*time.Second, 100*time.Second)
		return
	}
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
	if action == "sleep_lane" && sleepUnsupported(l) {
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
		reply, e = o.Registry.adminLaneCommand(ctx, s, action, params, func() bool { return !o.Registry.benchmarkLaneHeld(s, lane) })
	}
	if errors.Is(e, ErrOffline) || errors.Is(e, ErrStale) {
		laneConnectionError(w, action, e)
		return
	}
	o.commandResponse(w, reply, e)
}

// Wake sends its command directly, so callers can distinguish an absent
// session from one whose heartbeat expired.
func laneConnectionError(w http.ResponseWriter, action string, err error) {
	message := "Worker not connected"
	if action == "wake_lane" {
		message = ErrOffline.Error()
		if errors.Is(err, ErrStale) {
			message = "logosnode worker session is stale"
		}
	}
	opError(w, 503, message)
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
		if f.Reason == hostRAMPressure || f.Reason == sleepConflict {
			opError(w, 409, f.Error)
			return
		}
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
