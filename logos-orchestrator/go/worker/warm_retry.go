package worker

import (
	"context"
	"errors"
	"slices"
)

var errNoRetryLane = errors.New("no ready GPU lane for a stream retry")

// Recheck reserves a currently routable lane for the original provider and model.
// The previous attempt releases its booking before backoff. An offline worker,
// maintenance or a changed model inventory cannot move a retry to another provider.
func (l *WarmLease) Recheck(ctx context.Context, model string, tokens int) (*WarmLease, error) {
	r := l.registry
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A retry only consumes unbooked warm capacity. Queued work has priority.
	permit := benchmarkPermit(ctx)
	if len(r.warmQueue[model]) > 0 {
		r.dispatchWarm(model)
		if waiting := r.warmQueue[model]; len(waiting) > 0 && (permit == nil || slices.ContainsFunc(waiting, func(w *warmWaiter) bool { return benchmarkPermit(w.ctx) == permit })) {
			return nil, errNoRetryLane
		}
	}
	next := r.acquireWarmLocked([]int64{l.Provider}, model, tokens, l.Provider, permit)
	if next == nil {
		return nil, errNoRetryLane
	}
	return next, nil
}
