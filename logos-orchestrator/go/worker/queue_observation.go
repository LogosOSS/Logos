package worker

// Label uses the same buckets as admission, including custom priorities.
func (p QueuePriority) Label() string {
	switch p.bucket() {
	case 1:
		return "low"
	case 10:
		return "high"
	default:
		return "normal"
	}
}

// QueueDepth counts waiting requests, excluding active leases. All providers
// for a model share one queue.
func (r *Registry) QueueDepth(model string) (total, forModel int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, waiters := range r.warmQueue {
		total += len(waiters)
	}
	return total, len(r.warmQueue[model])
}
