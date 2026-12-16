package worker

// JournalHold restricts public traffic during recovery even if the worker has
// not connected yet. Old worker-wide journals can cover several displaced lanes.
type JournalHold struct {
	Provider    int64
	Model, Lane string
}

func (r *Registry) RestoreBenchmarkJournals(holds map[int64]JournalHold) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.journalHolds = holds
	r.wakeScheduler()
}
func (r *Registry) SetBenchmarkJournal(pair int64, hold JournalHold) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.journalHolds == nil {
		r.journalHolds = map[int64]JournalHold{}
	}
	if hold.Provider > 0 {
		r.journalHolds[pair] = hold
	} else {
		delete(r.journalHolds, pair)
	}
	r.wakeScheduler()
}
func (r *Registry) journalHeldLocked(provider int64, model, lane string, own int64) bool {
	for pair, j := range r.journalHolds {
		if -pair != own && j.Provider == provider && (model == "" && lane == "" || model == "*" || j.Model == "*" || j.Model == model || lane != "" && j.Lane == lane) {
			return true
		}
	}
	return false
}
