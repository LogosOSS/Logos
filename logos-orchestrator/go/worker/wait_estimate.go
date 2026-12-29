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

	if state, ok := r.warmReadiness(s, model, depth, prompt); ok {
		return state, true
	}
	if r.coldDisabled || r.ColdGuards == nil {
		return Readiness{}, false
	}
	plan := s.requestPlan(model)
	var action string
	var reclaim, stall float64
	if plan == nil {
		proposal := r.reclaim(s, model, time.Now(), true)
		if proposal == nil {
			return Readiness{}, false
		}
		action, reclaim, stall = proposal.targetCommand, proposal.reclaimSeconds, proposal.stallSeconds
	} else {
		if !r.benchmarkAllows(s, model, plan.lane, nil) || !hostFits(s.Runtime, plan.hostMB, s.pendingHost(model)) {
			return Readiness{}, false
		}
		action = plan.action
	}
	state := Readiness{Overhead: 45, Tier: "cold", Warmth: -1, Reclaim: reclaim}
	if action == "wake_lane" {
		state.Tier, state.Overhead, state.Warmth = "sleeping", 2.5, 0
	}
	if reclaim > 0 {
		state.Tier += "_reclaim"
	}
	var load laneLoad
	for _, l := range s.residency.rows {
		if l.Model == model {
			load.addTelemetry(l, s.warm.active[l.ID])
		}
	}
	state.Queue = load.wait(depth, r.latency[latencyKey{model, provider, "e2e"}].seconds)
	// The blocked interval can overlap the work already counted ahead.
	// A learned combined tier cost still supersedes the whole reclaim term.
	state.Reclaim = max(state.Reclaim, stall-state.Queue)
	return r.applyLearned(state, provider, model, prompt), true
}

func (r *Registry) warmReadiness(s *session, model string, depth, prompt int) (Readiness, bool) {
	var median float64
	var load laneLoad
	for _, l := range s.warm.lanes {
		if !r.canUseWarmLane(s, l, model, nil) {
			continue
		}
		// The full-context guarantee can be smaller than the batch of
		// shorter requests already decoding on this lane. Only the
		// engine's running gauge demonstrates additional concurrency.
		load.parallel += max(l.parallel, l.engineRunning)
		load.waiting += l.waiting
		load.running += l.engineRunning
		// Fresh leases postdate the report. Older leases overlap its
		// active count, as in bestWarmLocked.
		load.accepted += max(l.running+float64(s.warm.fresh[l.id]), float64(s.warm.active[l.id]))
		load.service = max(load.service, l.service)
		// A fast copy with a shorter context cannot serve the full prompt.
		if (l.window == 0 || prompt <= l.window) && l.medianTTFT > 0 && (median == 0 || l.medianTTFT < median) {
			median = l.medianTTFT
		}
	}
	if load.parallel == 0 {
		return Readiness{}, false
	}
	warmth := 0
	if load.accepted > 0 {
		warmth = 1 + max(0, depth) + int(load.waiting)
	}
	queue := load.wait(depth, r.latency[latencyKey{model, s.Provider, "e2e"}].seconds)
	state := r.applyLearned(Readiness{Tier: "warm", Warmth: warmth, Queue: queue}, s.Provider, model, prompt)
	// Engine TTFT already includes its own queue and prefill. Use it only
	// when neither a queue cost nor a learned component provides a forecast.
	if state.Seconds == 0 && median > 0 {
		state.Learned, state.Seconds = median, median
	}
	return state, true
}

type laneLoad struct{ parallel, waiting, running, accepted, service float64 }

func (l *laneLoad) addTelemetry(lane coldLane, booked int) {
	l.parallel += max(1, signalNumber(lane.Parallel))
	l.waiting += signalNumber(lane.Backend.Waiting)
	l.running += signalNumber(lane.Backend.Running)
	l.accepted += max(signalNumber(lane.Active), float64(booked))
	l.service = max(l.service, signalNumber(lane.Backend.Service))
}

// Reservations include requests waiting inside the engine. Subtract them
// before counting overflow, even if the latest engine scrape is behind.
func (l laneLoad) inUse() float64 { return max(l.running, l.accepted-l.waiting) }

func (l laneLoad) seconds(learned float64) float64 {
	if learned > 0 {
		return learned
	}
	if l.service > 0 {
		return l.service
	}
	return 3
}

func (l laneLoad) wait(depth int, learned float64) float64 {
	parallel := max(1, l.parallel)
	ahead := float64(max(0, depth)) + l.waiting + max(0, l.inUse()-parallel)
	return ahead * l.seconds(learned) / parallel
}

const idleReclaimSeconds = 3.0

// Eviction must also wait for the running batch and its final partial round.
func estimateDrain(lane coldLane, booked int) float64 {
	var load laneLoad
	load.addTelemetry(lane, booked)
	rounds := math.Ceil((load.inUse() + load.waiting) / load.parallel)
	return idleReclaimSeconds + rounds*load.seconds(0)
}

func (r *Registry) ExpectedWait(provider int64, model string) (float64, bool) {
	observation, ok := r.ReadinessFor(provider, model)
	return observation.Seconds, ok
}
