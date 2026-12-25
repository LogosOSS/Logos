package worker

import (
	"context"
	"maps"
	"slices"
	"time"
)

const reconnectGrace = 2 * time.Minute

type reconnectWindow struct {
	started time.Time
	dropped map[int64]time.Time
}

func (r *Registry) disconnectLocked(s *session) {
	if r.sessions[s.Provider] != s {
		return
	}
	delete(r.sessions, s.Provider)
	now := time.Now()
	if r.reconnect.dropped == nil {
		r.reconnect.dropped = make(map[int64]time.Time)
	}
	maps.DeleteFunc(r.reconnect.dropped, func(_ int64, at time.Time) bool {
		return now.Sub(at) >= reconnectGrace
	})
	r.reconnect.dropped[s.Provider] = now
	r.wakeScheduler()
}

// WorkerModel is a deployment already authorized for this request.
type WorkerModel struct {
	Provider int64
	Model    string
}

func (r *Registry) connectedLocked(targets []WorkerModel, needStatus bool) bool {
	for _, target := range targets {
		s, err := r.active(target.Provider)
		if err != nil || needStatus && !s.HasStatus {
			continue
		}
		if len(s.Capabilities) == 0 || slices.Contains(s.Capabilities, target.Model) {
			return true
		}
	}
	return false
}

// WaitForConnection bounds reconnects separately from queueing for capacity.
// Automatic selection needs a first status to estimate wait. Named requests
// can proceed to the regular queue as soon as the worker reconnects.
func (r *Registry) WaitForConnection(ctx context.Context, targets []WorkerModel, timeout time.Duration, needStatus bool) bool {
	if len(targets) == 0 || ctx.Err() != nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connectedLocked(targets, needStatus) {
		return true
	}
	// Freeze the deadline on entry. An unrelated drop or repeated wake-up
	// must never give an existing request a new two-minute window.
	anchor := r.reconnect.started
	for _, target := range targets {
		if drop := r.reconnect.dropped[target.Provider]; drop.After(anchor) {
			anchor = drop
		}
	}
	left := time.Until(anchor.Add(reconnectGrace))
	if left <= 0 {
		return false
	}
	if timeout > 0 {
		left = min(left, timeout)
	}
	wait, cancel := context.WithTimeout(ctx, left)
	defer cancel()
	for wait.Err() == nil {
		if r.warmChanged == nil {
			r.warmChanged = make(chan struct{})
		}
		changed := r.warmChanged
		r.mu.Unlock()
		select {
		case <-wait.Done():
		case <-changed:
		}
		r.mu.Lock()
		if r.connectedLocked(targets, needStatus) {
			return wait.Err() == nil
		}
	}
	return false
}
