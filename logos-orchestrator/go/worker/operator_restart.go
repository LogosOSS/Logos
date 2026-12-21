package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const restartReserved = "Worker is reserved for benchmarks. The lane was not restarted."

type restartResult struct {
	code int
	body map[string]any
}

func restartFailed(code int, message string) restartResult {
	return restartResult{code, map[string]any{"error": message}}
}

// A provider-wide reservation and a manual reservation of one model both
// exclude a restart. Recheck under the command lock after draining.
func (r *Registry) restartConflict(s *session) string {
	switch {
	case r.benchmarkHeldLocked(s.Provider, "", ""):
		return restartReserved
	case s.calibrating:
		return "Worker is calibrating. The lane was not restarted."
	case r.cordonedLocked(s.Provider):
		return "Worker is cordoned for maintenance. The lane was not restarted."
	}
	return ""
}

func (r *Registry) holdRestart(s *session, lane string) restartResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.Provider] != s {
		return restartFailed(503, "Worker not connected")
	}
	if !s.HasStatus {
		return restartFailed(503, "Worker has not sent its first status yet")
	}
	if _, ok := s.residency.lane(lane); !ok {
		return restartFailed(404, fmt.Sprintf("Lane '%s' not found on this worker", lane))
	}
	if r.coldDisabled || r.ColdGuards == nil {
		return restartResult{503, map[string]any{"detail": "Capacity planner not ready"}}
	}
	if conflict := r.restartConflict(s); conflict != "" {
		return restartFailed(409, conflict)
	}
	if s.residency.restarting[lane] {
		return restartFailed(409, fmt.Sprintf("Lane '%s' is already restarting.", lane))
	}
	if s.residency.action != nil || s.cold != nil {
		return restartFailed(409, "The worker is changing its lanes. Try again after it finishes.")
	}
	if s.residency.restarting == nil {
		s.residency.restarting = map[string]bool{}
	}
	s.residency.restarting[lane] = true
	r.wakeScheduler()
	return restartResult{}
}

func (o Operations) restartLane(w http.ResponseWriter, q *http.Request, s *session, lane string, idleBudget, answerBudget time.Duration) {
	if failure := o.Registry.holdRestart(s, lane); failure.code != 0 {
		writeJSON(w, failure.code, failure.body)
		return
	}
	// The restart belongs to this socket, even when the servlet stops waiting.
	result := make(chan restartResult, 1)
	go o.runRestart(s, lane, idleBudget, result)
	timer := time.NewTimer(answerBudget)
	defer timer.Stop()
	select {
	case answer := <-result:
		writeJSON(w, answer.code, answer.body)
	case <-timer.C:
		writeJSON(w, 202, map[string]any{"ok": true, "restarting": true, "lane_id": lane})
	case <-q.Context().Done():
	}
}

func (r *Registry) waitRestartIdle(s *session, lane string, budget time.Duration) restartResult {
	ctx, cancel := context.WithTimeout(s.life, budget)
	defer cancel()
	for {
		r.mu.Lock()
		l, ok := s.residency.lane(lane)
		busy := max(s.warm.active[lane], int(signalNumber(l.Active)), int(signalNumber(l.Backend.Running)+signalNumber(l.Backend.Waiting)))
		changed := r.changeLocked()
		r.mu.Unlock()
		if !ok {
			return restartFailed(404, fmt.Sprintf("Lane '%s' not found on this worker", lane))
		}
		if busy == 0 {
			return restartResult{}
		}
		select {
		case <-ctx.Done():
			if s.life.Err() != nil {
				return restartFailed(503, "Worker not connected")
			}
			return restartFailed(409, fmt.Sprintf("Lane '%s' still serves %d request(s). It was not restarted.", lane, busy))
		case <-changed:
		}
	}
}

func (o Operations) runRestart(s *session, lane string, idleBudget time.Duration, result chan<- restartResult) {
	r := o.Registry
	outcome := r.waitRestartIdle(s, lane, idleBudget)
	var reply Frame
	if outcome.code == 0 {
		reply, outcome = o.dispatchRestart(s, lane)
	}
	if reply.ID != "" {
		result <- outcome
		r.awaitRestartStatus(s, lane, reply)
	}
	r.mu.Lock()
	delete(s.residency.restarting, lane)
	r.wakeScheduler()
	r.mu.Unlock()
	if reply.ID == "" {
		result <- outcome
	}
}

func (o Operations) dispatchRestart(s *session, lane string) (Frame, restartResult) {
	r := o.Registry
	ctx, cancel := context.WithTimeout(s.life, 15*time.Minute)
	defer cancel()
	holds, err := o.Store.LaneHolds(ctx, s.Provider)
	if err != nil {
		return Frame{}, restartFailed(503, "Could not read benchmark reservations")
	}
	if len(holds) > 0 {
		return Frame{}, restartFailed(409, restartReserved)
	}
	var conflict string
	allowed := func() bool {
		conflict = r.restartConflict(s)
		l, ok := s.residency.lane(lane)
		if conflict == "" && (!ok || busyLane(s, l)) {
			conflict = "Lane no longer idle or available."
		}
		return conflict == ""
	}
	params := map[string]any{"lane_id": lane, "updates": map[string]any{}, "require_idle": true, "force_restart": true, "from_node_config": true}
	f, err := r.commandGuarded(ctx, s.Provider, "reconfigure_lane", params, s, allowed)
	switch {
	case errors.Is(err, errColdSuperseded):
		return f, restartFailed(409, conflict)
	case s.life.Err() != nil || errors.Is(err, ErrOffline) || errors.Is(err, ErrStale):
		return f, restartFailed(503, "Worker not connected")
	case err != nil:
		return f, restartFailed(502, err.Error())
	case !f.Success:
		return f, restartFailed(502, f.Error)
	}
	if len(f.Result) == 0 {
		f.Result = json.RawMessage("{}")
	}
	return f, restartResult{200, map[string]any{"ok": true, "restarted": true, "lane": f.Result}}
}

// A status sampled before reconfiguration can arrive after the reply. A failed
// replacement can remove a lane, so even a refusal needs a fresh observation.
func (r *Registry) awaitRestartStatus(s *session, lane string, reply Frame) {
	ctx, cancel := context.WithTimeout(s.life, 30*time.Second)
	defer cancel()
	for {
		r.mu.Lock()
		l, exists := s.residency.lane(lane)
		fresh := s.statuses > reply.statusesBefore
		var revision *int64
		if reply.LifecycleRevision != nil && json.Unmarshal(s.Runtime["lifecycle_revision"], &revision) == nil && revision != nil {
			fresh = *revision >= *reply.LifecycleRevision
		}
		changed := r.changeLocked()
		r.mu.Unlock()
		if fresh || !exists || l.State == "sleeping" {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}
