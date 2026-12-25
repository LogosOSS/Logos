package device

import (
	"context"
	"sync"
	"time"
)

type HealthReading struct {
	done   chan struct{}
	result map[string]any
}

// LiveHealth lets concurrent callers share an outstanding driver query. When the
// query completes the next caller always starts a new one.
type LiveHealth struct {
	mu      sync.Mutex
	pending *HealthReading
	probe   func(context.Context) map[string]any
}

// Start takes a live reading while the caller independently collects lane metrics.
func (h *LiveHealth) Start(ctx context.Context) *HealthReading {
	h.mu.Lock()
	r := h.pending
	if r == nil {
		r = &HealthReading{done: make(chan struct{})}
		h.pending = r
		probe := h.probe
		if probe == nil {
			probe = Health
		}
		go func() {
			// A disconnected command must not cancel another live caller's sample.
			deadline, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer cancel()
			result := probe(deadline)
			h.mu.Lock()
			r.result = result
			h.pending = nil
			close(r.done)
			h.mu.Unlock()
		}()
	}
	h.mu.Unlock()
	return r
}

func (r *HealthReading) Wait(ctx context.Context) (map[string]any, error) {
	select {
	case <-r.done:
		return r.result, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *LiveHealth) Read(ctx context.Context) (map[string]any, error) { return h.Start(ctx).Wait(ctx) }
