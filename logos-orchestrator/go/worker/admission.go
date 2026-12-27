package worker

type admissionState struct {
	liveLanes, parallel, step int
	loaded                    bool
	reason                    string
}

// Distinguish an engine with work already waiting from a clear lane
// whose dispatch budget is exhausted until the next status report.
func (r *Registry) admissionFor(s *session, model string, reserved bool, permit *BenchmarkReservation) admissionState {
	state := admissionState{reason: "no_ready_lane"}
	if s == nil {
		return state
	}
	state.liveLanes = s.warm.liveLanes[model]
	backlogged, clearLane := false, false
	for _, l := range s.warm.lanes {
		if l.model != model {
			continue
		}
		state.loaded = true
		state.parallel += int(l.parallel)
		// The debug view reports a model-wide reservation separately from headroom.
		if !reserved && !r.benchmarkAllows(s, model, l.id, permit) {
			continue
		}
		if !s.warm.healthy || s.calibrating || s.residency.blocked(l.id) || (s.cold != nil && s.cold.lane == l.id) {
			continue
		}
		if l.waiting > 0 {
			backlogged = true
			continue
		}
		clearLane = true
		state.step += max(0, l.step-s.warm.fresh[l.id])
	}
	remaining := bookingLimit(state.liveLanes) - s.bookedModels[model]
	state.step = min(state.step, max(0, remaining))
	switch {
	case remaining <= 0:
		state.reason = "worker_capacity"
	case state.step > 0:
		state.reason = ""
	case clearLane:
		state.reason = "awaiting_signal"
	case backlogged:
		state.reason = "backend_queue"
	}
	return state
}

// A request queues once, even if several providers could serve it.
// Attribute it to the best fitting provider, using the same snapshot
// as the scheduler debug view.
func (r *Registry) holdReason(w *warmWaiter, model string) string {
	permit := benchmarkPermit(w.ctx)
	target, _ := r.bestWarmLocked(w.providers, model, w.tokens, w.preferred, permit)
	state := r.admissionFor(target, model, false, permit)
	if state.reason == "backend_queue" || state.reason == "awaiting_signal" {
		return state.reason
	}
	return "worker_capacity"
}
