package main

import (
	"context"
	"time"
)

// Core stops counting the row as soon as the transition commits. Protect the
// budget before sending it, including while a helper or launch is still live.
func (s *sessionManager) holdCancellation(row record) func() {
	if stringAt(row, "status") == "queued" {
		return func() {}
	}
	mb := int(idAt(row, "memory_mb"))
	if mb <= 0 {
		mb = s.w.cfg.defaultMB
	}
	s.mu.Lock()
	s.cancellingMB += mb
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.cancellingMB -= mb
		s.mu.Unlock()
	}
}

func (s *sessionManager) cleanupCancelled(ctx context.Context, id int64, j *job) error {
	// The cancellation already holds the budget across both passes.
	if err := s.cleanupID(ctx, id, 0); err != nil || j == nil {
		return err
	}
	select {
	case <-j.done:
		// Docker may have completed a create while the first pass ran.
		return s.cleanupID(ctx, id, 0)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A terminal row is no longer visited by the scheduler. Retry independently
// of the operator request until shutdown, when reconciliation takes over.
func (s *sessionManager) retryCancelledCleanup(id int64, j *job, release func()) {
	s.tasks.Go(func() {
		defer release()
		for wait(s.ctx, 5*time.Second) == nil {
			if s.cleanupCancelled(s.ctx, id, j) == nil {
				return
			}
		}
	})
}

func (s *sessionManager) cancel(ctx context.Context, id int64) (bool, error) {
	for ctx.Err() == nil {
		var row record
		if err := s.w.core.store(ctx, "get_session", record{"session_id": id}, false, &row); err != nil {
			return false, err
		}
		status := stringAt(row, "status")
		switch status {
		case "starting", "running", "paused", "finalizing", "queued":
		default:
			return false, nil
		}
		release := s.holdCancellation(row)
		ok, err := s.transition(ctx, id, "cancelled", record{"expected_status": status, "finished_at": clockString()})
		if err != nil || !ok {
			release()
			if err != nil {
				return false, err
			}
			continue
		}
		s.mu.Lock()
		j := s.jobs[id]
		if j != nil {
			j.cancel()
		}
		s.mu.Unlock()
		recordErr := s.event(ctx, id, "status", record{"status": "cancelled"})
		if err = s.cleanupCancelled(ctx, id, j); err != nil {
			s.retryCancelledCleanup(id, j, release)
			return false, err
		}
		release()
		return true, recordErr
	}
	return false, ctx.Err()
}
