package worker

import "time"

// A timeout belongs to the attempted lane. Another ready copy of the
// model must not clear it. A retry under a new ID must not bypass it.
func (r *Registry) markFailedLoad(s *session, model, lane string, now time.Time) {
	if s.failedLoads == nil {
		s.failedLoads = make(map[string]string)
	}
	s.failedLoads[lane] = model
	r.holdCold(s, model, now, r.coldLoadDelay)
}

func (r *Registry) holdCold(s *session, model string, now time.Time, delay time.Duration) {
	if r.coldCooldown == nil {
		r.coldCooldown = make(map[coldKey]time.Time)
	}
	key := coldKey{s.Provider, model}
	if !now.Before(r.coldCooldown[key]) {
		r.coldCooldown[key] = now.Add(delay)
	}
}

// Reconcile statuses under Registry.mu. A late successful start can end
// backoff early. Process errors afterwards so a healthy sibling never wins
// over a failure reported in the same snapshot.
func (r *Registry) reconcileLoadFailures(s *session, now time.Time) {
	for lane, model := range s.failedLoads {
		row, ok := s.residency.lane(lane)
		if !ok || row.Model != model {
			delete(s.failedLoads, lane)
			continue
		}
		if row.State == "loaded" || row.State == "running" {
			delete(s.failedLoads, lane)
			delete(r.coldCooldown, coldKey{s.Provider, model})
		}
	}
	for _, row := range s.residency.rows {
		if row.ID == "" || row.Model == "" {
			continue
		}
		if row.State == "error" || row.State == "starting" && s.failedLoads[row.ID] == row.Model {
			r.markFailedLoad(s, row.Model, row.ID, now)
		}
	}
}
