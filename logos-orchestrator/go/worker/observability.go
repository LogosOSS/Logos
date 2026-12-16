package worker

import (
	"encoding/json"
	"maps"
	"time"
)

type WorkerMetrics struct {
	Provider int64
	ID       string
	Runtime  map[string]json.RawMessage
	Text     string
}

func (r *Registry) MetricsSnapshot() ([]WorkerMetrics, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := make([]WorkerMetrics, 0, len(r.sessions))
	for _, s := range r.sessions {
		if time.Since(s.Heartbeat) <= r.stale {
			result = append(result, WorkerMetrics{s.Provider, s.Worker, maps.Clone(s.Runtime), s.metricsText})
		}
	}
	queued := 0
	for _, req := range r.tracked {
		if req.started.IsZero() {
			queued++
		}
	}
	return result, queued
}
