package worker

import (
	"cmp"
	"context"
	"slices"
	"time"
)

// QueuePriority preserves the pipeline's three buckets, raw priority and
// caller role. Equal entries retain arrival order.
type QueuePriority struct{ Value, Role int }

func (p QueuePriority) bucket() int {
	switch p.Value {
	case 1, 10:
		return p.Value
	default:
		return 5
	}
}
func (p QueuePriority) before(other QueuePriority) bool {
	return cmp.Or(cmp.Compare(p.bucket(), other.bucket()), cmp.Compare(p.Value, other.Value), cmp.Compare(p.Role, other.Role)) > 0
}

type warmWaiter struct {
	predictedProvider int64
	coldAtQueue       bool
	peers             PeerRouting
	arrived           time.Time
	preferred         int64
	ctx               context.Context
	providers         []int64
	tokens            int
	priority          QueuePriority
	lease             *WarmLease
}

func (r *Registry) enqueueWarm(model string, w *warmWaiter) {
	if r.warmQueue == nil {
		r.warmQueue = make(map[string][]*warmWaiter)
	}
	if r.planner.mode == "demand" || r.planner.mode == "lru" || len(w.providers) > 1 && w.peers.QueueEstimates != nil {
		w.coldAtQueue = r.coldAtQueue(model, w)
	}
	queue := r.warmQueue[model]
	i := slices.IndexFunc(queue, func(other *warmWaiter) bool { return w.priority.before(other.priority) })
	if i < 0 {
		i = len(queue)
	}
	r.warmQueue[model] = slices.Insert(queue, i, w)
}

// Bind every booking under the same lock as its worker snapshot. A request
// restricted to a busy worker cannot stall requests eligible on another one.
func (r *Registry) dispatchWarm(model string) {
	queue := r.warmQueue[model]
	// Earlier grants are already reflected in active bookings. Count only
	// still-waiting predecessors, never this request or later arrivals.
	ahead := make(map[int64]int)
	rest := slices.DeleteFunc(queue, func(w *warmWaiter) bool {
		if w.ctx.Err() != nil {
			return true
		}
		permit := benchmarkPermit(w.ctx)
		peers := w.peers
		peers.ahead = ahead
		candidates := r.immediateProviders(w.providers, model, w.tokens, w.preferred, peers, permit)
		w.lease = r.acquireWarmLocked(candidates, model, w.tokens, w.preferred, permit)
		if w.lease == nil {
			for _, id := range w.providers {
				ahead[id]++
			}
			return false
		}
		w.lease.PredictedProvider = w.predictedProvider
		return true
	})
	if len(rest) == 0 {
		delete(r.warmQueue, model)
	} else {
		r.warmQueue[model] = rest
		for _, waiter := range rest {
			r.startColdLocked(model, waiter)
		}
	}
	// Dropping the last canceled request also releases a pending drain,
	// even when no lease or status changes.
	if len(rest) != len(queue) {
		r.wakeScheduler()
	}
}

func (r *Registry) AcquireWarm(ctx context.Context, providers []int64, model string, tokens int) (*WarmLease, error) {
	return r.AcquireQueued(ctx, providers, model, tokens, QueuePriority{Value: 5}, PeerRouting{})
}

func (r *Registry) AcquireQueued(ctx context.Context, providers []int64, model string, tokens int, priority QueuePriority, peers PeerRouting) (*WarmLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	keys, _ := ctx.Value(prefixContextKey{}).([]prefixBlock)
	r.mu.Lock()
	// A request can be canceled while waiting for the admission lock.
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return nil, err
	}
	preferred := r.prefix.lookup(keys, time.Now())
	if len(r.warmQueue[model]) == 0 {
		permit := benchmarkPermit(ctx)
		immediate := r.immediateProviders(providers, model, tokens, preferred, peers, permit)
		if lease := r.acquireWarmLocked(immediate, model, tokens, preferred, permit); lease != nil {
			r.recordPrefix(keys, preferred, lease.Provider)
			r.prefix.record(keys, lease.Provider, time.Now())
			r.mu.Unlock()
			return lease, nil
		}
	}
	w := &warmWaiter{peers: peers, arrived: time.Now(), ctx: ctx, providers: providers, tokens: tokens, priority: priority, preferred: preferred}
	r.enqueueWarm(model, w)
	if r.metrics != nil {
		r.metrics.holds.WithLabelValues(r.holdReason(w, model)).Inc()
	}
	for first := true; ; first = false {
		r.dispatchWarm(model)
		if err := ctx.Err(); err != nil {
			lease := w.lease
			r.recordPrefix(keys, preferred, 0)
			r.mu.Unlock()
			if lease != nil {
				lease.Release()
			}
			return nil, err
		}
		if w.lease != nil {
			r.recordPrefix(keys, preferred, w.lease.Provider)
			if r.metrics != nil {
				r.metrics.wait.Observe(time.Since(w.arrived).Seconds())
			}
			r.prefix.record(keys, w.lease.Provider, time.Now())
			r.mu.Unlock()
			return w.lease, nil
		}
		if first {
			r.hintDemandCycle(model, w)
		}
		if r.warmChanged == nil {
			r.warmChanged = make(chan struct{})
		}
		changed := r.warmChanged
		r.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		r.mu.Lock()
	}
}
