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
	arrived   time.Time
	preferred int64
	ctx       context.Context
	providers []int64
	tokens    int
	priority  QueuePriority
	lease     *WarmLease
}

func (r *Registry) enqueueWarm(model string, w *warmWaiter) {
	if r.warmQueue == nil {
		r.warmQueue = make(map[string][]*warmWaiter)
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
	granted := false
	rest := slices.DeleteFunc(r.warmQueue[model], func(w *warmWaiter) bool {
		if w.ctx.Err() != nil {
			return true
		}
		w.lease = r.acquireWarmLocked(w.providers, model, w.tokens, w.preferred, benchmarkPermit(w.ctx))
		if w.lease == nil {
			return false
		}
		granted = true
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
	if granted {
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
	w := &warmWaiter{arrived: time.Now(), ctx: ctx, providers: providers, tokens: tokens, priority: priority, preferred: preferred}
	r.enqueueWarm(model, w)
	if r.metrics != nil {
		r.metrics.holds.WithLabelValues("worker_capacity").Inc()
	}
	for {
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
