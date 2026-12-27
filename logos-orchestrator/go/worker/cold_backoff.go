package worker

import (
	"log"
	"time"
)

// A timeout belongs to the attempted lane. Another ready copy of the
// model must not clear it. A retry under a new ID must not bypass it.
func (r *Registry) markFailedLoad(s *session, model, lane string, now time.Time) {
	if s.failedLoads == nil {
		s.failedLoads = make(map[string]string)
	}
	s.failedLoads[lane] = model
	r.holdCold(s, model, now, r.coldLoadDelay)
}

// holdCold reports whether a new cooldown started.
func (r *Registry) holdCold(s *session, model string, now time.Time, delay time.Duration) bool {
	if r.coldCooldown == nil {
		r.coldCooldown = make(map[coldKey]time.Time)
	}
	key := coldKey{s.Provider, model}
	if now.Before(r.coldCooldown[key]) {
		return false
	}
	r.coldCooldown[key] = now.Add(delay)
	return true
}

// Reconcile statuses under Registry.mu. A late successful start can end
// backoff early. Process errors afterwards so a healthy sibling never wins
// over a failure reported in the same snapshot.
func (r *Registry) reconcileLoadFailures(s *session, now time.Time) {
	r.clearFinishedLoads(s)
	for _, row := range s.residency.rows {
		if row.ID == "" || row.Model == "" {
			continue
		}
		switch row.State {
		case "error":
			r.markFailedLoad(s, row.Model, row.ID, now)
		case "starting":
			if s.failedLoads[row.ID] == row.Model && r.holdCold(s, row.Model, now, r.coldLoadDelay) {
				log.Printf("lane %q failed to load and is not serving", row.ID)
			}
		}
	}
}

func (r *Registry) clearFinishedLoads(s *session) {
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
}
