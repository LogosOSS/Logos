package worker

import (
	"math"
	"slices"
	"time"
)

type Readiness struct {
	Seconds float64
	Tier    string
	Warmth  int
}

// ReadinessFor estimates queue and load time from the same worker status used
// to grant capacity. A model on a disconnected or reserved node is ineligible.
func (r *Registry) ReadinessFor(provider int64, model string) (Readiness, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, err := r.active(provider)
	if err != nil || !s.HasStatus || !s.warm.healthy || s.calibrating || r.cordonedLocked(provider) ||
		(len(s.Capabilities) > 0 && !slices.Contains(s.Capabilities, model)) {
		return Readiness{}, false
	}
	var parallel, queued, running, accepted, service float64
	for _, l := range s.warm.lanes {
		if l.model != model || s.residency.blocked(l.id) {
			continue
		}
		parallel += l.parallel
		queued += l.waiting
		running += l.running
		accepted += float64(s.warm.active[l.id])
		service = max(service, l.service)
	}
	depth := 0
	for _, w := range r.warmQueue[model] {
		if slices.Contains(w.providers, provider) {
			depth++
		}
	}
	if parallel > 0 {
		if service <= 0 {
			service = 3
		}
		inUse := max(running, accepted-queued)
		warmth := 0
		if inUse >= 1 {
			warmth = 1 + depth + int(queued)
		}
		return Readiness{(float64(depth) + queued + max(0, inUse-parallel)) * service / parallel, "warm", warmth}, true
	}
	if r.coldDisabled || r.ColdGuards == nil {
		return Readiness{}, false
	}
	p := s.coldPlan(model)
	if p == nil {
		proposal := r.reclaim(s, model, time.Now(), true)
		if proposal == nil {
			return Readiness{}, false
		}
		seconds, tier, warmth := 48., "cold_reclaim", -1
		for _, l := range s.residency.rows {
			if l.Model == model && l.Sleep == "sleeping" {
				seconds, tier, warmth = 5.5, "sleeping_reclaim", 0
			}
		}
		if l, ok := s.residency.lane(proposal.lane); ok && busyLane(s, l) {
			seconds += 27
		}
		return Readiness{seconds + 3*float64(depth), tier, warmth}, true
	}
	estimate := Readiness{45, "cold", -1}
	if p.action == "wake_lane" {
		estimate = Readiness{2.5, "sleeping", 0}
	}
	estimate.Seconds += 3 * math.Max(0, float64(depth))
	return estimate, true
}

func (r *Registry) ExpectedWait(provider int64, model string) (float64, bool) {
	observation, ok := r.ReadinessFor(provider, model)
	return observation.Seconds, ok
}
