package main

import "context"

// Core stops counting the row as soon as the transition commits. Protect the
// budget before sending it, including while a helper or launch is still live.
func (s *sessionManager) holdCancellation(row record) func() {
	if stringAt(row, "status") == "queued" {
		return func() {}
	}
	return s.holdMemory(int(idAt(row, "memory_mb")))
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
		if err != nil {
			s.releaseWhenStopped(stringAt(row, "container_id"), release)
			return false, err
		}
		if !ok {
			release()
			continue
		}
		s.mu.Lock()
		j := s.jobs[id]
		if j != nil {
			j.cancel()
		}
		s.mu.Unlock()
		recordErr := s.event(ctx, id, "status", record{"status": "cancelled"})
		if err = s.cleanupTerminal(ctx, id, j, release); err != nil {
			return false, err
		}
		return true, recordErr
	}
	return false, ctx.Err()
}
