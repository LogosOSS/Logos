package capacity

import "fmt"

// MinSessionMB bounds the number of mixed-size sessions that can share a budget.
const MinSessionMB = 512

func (r Reading) Saturated() bool { return r.QueueTotal > 0 || !r.Dynamic && r.Load >= 1 }

func (r Reading) knownCapacity() (bool, string) {
	if !r.OK {
		return false, "capacity unknown (" + r.Detail + ")"
	}
	if !r.Reclaimable {
		return false, "nothing to reclaim (" + r.Detail + ")"
	}
	return true, ""
}
func (r Reading) dispatchWindow() (bool, string) {
	if r.QueueTotal > 0 {
		return false, fmt.Sprintf("users are queueing (%d waiting)", r.QueueTotal)
	}
	if r.AvailableSlots <= 0 {
		return false, "waiting for a fresh engine observation with dispatch headroom"
	}
	return true, r.Detail
}
func (r Reading) Start(running, paused, ceiling int, threshold float64) (bool, string) {
	if ok, reason := r.knownCapacity(); !ok {
		return ok, reason
	}
	if ceiling <= 0 {
		return false, "the parallel ceiling is set to zero"
	}
	if running+paused >= ceiling {
		return false, fmt.Sprintf("at the parallel-session ceiling (%d/%d)", running+paused, ceiling)
	}
	if r.Dynamic || r.QueueTotal > 0 {
		return r.dispatchWindow()
	}
	if r.Load >= threshold {
		return false, fmt.Sprintf("load %.0f%% is at or above the start threshold %.0f%%", 100*r.Load, 100*threshold)
	}
	if r.CachePressure >= 0.9 {
		return false, fmt.Sprintf("the model's KV cache is %.0f%% full", 100*r.CachePressure)
	}
	return true, fmt.Sprintf("load %.0f%%, %s", 100*r.Load, r.Detail)
}
func (r Reading) Pause(threshold float64) (bool, string) {
	if !r.OK {
		return true, "capacity unknown (" + r.Detail + ")"
	}
	if r.QueueTotal > 0 {
		return true, fmt.Sprintf("users are queueing (%d waiting)", r.QueueTotal)
	}
	if r.Dynamic {
		return false, "no user backlog in the current engine observation"
	}
	if r.Load >= threshold {
		return true, fmt.Sprintf("load %.0f%% is at or above the pause threshold %.0f%%", 100*r.Load, 100*threshold)
	}
	return false, fmt.Sprintf("load %.0f%%", 100*r.Load)
}
func (r Reading) Resume(threshold float64) (bool, string) {
	if ok, reason := r.knownCapacity(); !ok {
		return ok, reason
	}
	if r.Dynamic || r.QueueTotal > 0 {
		return r.dispatchWindow()
	}
	if r.Load >= threshold {
		return false, fmt.Sprintf("load %.0f%% still above resume threshold", 100*r.Load)
	}
	return true, fmt.Sprintf("load %.0f%%", 100*r.Load)
}
