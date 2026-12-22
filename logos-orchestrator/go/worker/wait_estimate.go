package worker

import (
	"math"
	"slices"
	"time"
)

type Readiness struct {
	GPUWeight                                           float64 `json:"-"`
	Seconds, Queue, Overhead, Learned, Prefill, Reclaim float64
	Tier                                                string
	Warmth                                              int
}

// ReadinessFor estimates queue and load time from the same worker status used
// to grant capacity. A model on a disconnected or reserved node is ineligible.
func (r *Registry) ReadinessFor(provider int64, model string) (Readiness, bool) {
	return r.Estimate(provider, model, 0)
}
func (r *Registry) Estimate(provider int64, model string, prompt int) (Readiness, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	estimate, ok := r.estimateLocked(provider, model, prompt)
	if ok && r.planner.mode != "simple" {
		estimate.GPUWeight = r.sessions[provider].routingWeight()
	}
	return estimate, ok
}

func (r *Registry) estimateLocked(provider int64, model string, prompt int) (Readiness, bool) {
	return r.estimateWithDepth(provider, model, prompt, r.providerQueueDepth(provider, model))
}

func (r *Registry) providerQueueDepth(provider int64, model string) int {
	depth := 0
	for _, w := range r.warmQueue[model] {
		if slices.Contains(w.providers, provider) {
			depth++
		}
	}
	return depth
}

func (r *Registry) estimateWithDepth(provider int64, model string, prompt, depth int) (Readiness, bool) {
	s, err := r.active(provider)
	if err != nil || !s.HasStatus || !s.warm.healthy || s.calibrating || r.cordonedLocked(provider) || !r.benchmarkAllows(s, model, "", nil) ||
		(len(s.Capabilities) > 0 && !slices.Contains(s.Capabilities, model)) {
		return Readiness{}, false
	}
	var parallel, queued, running, accepted, service float64
	for _, l := range s.warm.lanes {
		if !r.canUseWarmLane(s, l, model, nil) {
			continue
		}
		parallel += l.parallel
		queued += l.waiting
		running += l.running
		accepted += float64(s.warm.active[l.id])
		service = max(service, l.service)
	}
	if parallel > 0 {
		if learned := r.latency[latencyKey{model, provider, "e2e"}].seconds; learned > 0 {
			service = learned
		}
		if service <= 0 {
			service = 3
		}
		inUse := max(running, accepted-queued)
		warmth := 0
		if inUse >= 1 {
			warmth = 1 + depth + int(queued)
		}
		queue := (float64(depth) + queued + max(0, inUse-parallel)) * service / parallel
		return r.applyLearned(Readiness{Seconds: queue, Queue: queue, Tier: "warm", Warmth: warmth}, provider, model, prompt), true
	}
	if r.coldDisabled || r.ColdGuards == nil {
		return Readiness{}, false
	}
	p := s.coldPlan(model)
	if p != nil && (!r.benchmarkAllows(s, model, p.lane, nil) || !hostFits(s.Runtime, p.hostMB, s.pendingHost(model))) {
		return Readiness{}, false
	}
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
		queue := 3 * float64(depth)
		overhead := 45.
		if tier == "sleeping_reclaim" {
			overhead = 2.5
		}
		return r.applyLearned(Readiness{Queue: queue, Overhead: overhead, Reclaim: seconds - overhead, Tier: tier, Warmth: warmth}, provider, model, prompt), true
	}
	estimate := Readiness{Seconds: 45, Overhead: 45, Tier: "cold", Warmth: -1}
	if p.action == "wake_lane" {
		estimate = Readiness{Seconds: 2.5, Overhead: 2.5, Tier: "sleeping"}
	}
	estimate.Queue = 3 * math.Max(0, float64(depth))
	estimate.Seconds += estimate.Queue
	return r.applyLearned(estimate, provider, model, prompt), true
}

func (r *Registry) ExpectedWait(provider int64, model string) (float64, bool) {
	observation, ok := r.ReadinessFor(provider, model)
	return observation.Seconds, ok
}
