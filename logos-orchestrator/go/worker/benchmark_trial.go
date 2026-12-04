package worker

// BenchmarkTrial returns a running child benchmark only while its nightly
// parent owns this exact model on the current live worker session.
func (r *Registry) BenchmarkTrial(provider int64, model string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.active(provider)
	if err != nil {
		return 0
	}
	h := s.benchmark
	if h == nil || h.parent == nil || h.parent.owner >= 0 || h.owner <= 0 || h.model != model {
		return 0
	}
	return h.owner
}
