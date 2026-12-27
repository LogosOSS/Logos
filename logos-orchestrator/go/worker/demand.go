package worker

import (
	"math"
	"slices"
	"time"
)

const (
	cycleDecay   = .7
	latentWeight = .5
)

type modelDemand struct {
	count   uint64
	score   float64
	warmup  float64
	updated time.Time
	tick    time.Time
	recent  []time.Time
}

func (d *modelDemand) value(now time.Time, cycle time.Duration) float64 {
	regular, warmup := d.scores(now, cycle)
	return regular + warmup
}

// Warmups can place a first lane only on the caller's permitted workers.
// Exclude their weight when deciding whether to replicate across the cluster.
func (d *modelDemand) replicaValue(now time.Time, cycle time.Duration) float64 {
	regular, _ := d.scores(now, cycle)
	return regular
}

func (d *modelDemand) scores(now time.Time, cycle time.Duration) (float64, float64) {
	if d == nil || cycle <= 0 {
		return 0, 0
	}
	// Ticks are shared across models and workers. A request immediately
	// before the next tick gets the same decay as one at the cycle start.
	tick := d.tick
	if tick.IsZero() {
		tick = d.updated
	}
	cycles := max(0, now.Sub(tick)/cycle)
	factor := math.Pow(cycleDecay, float64(cycles))
	regular, warmup := d.score*factor, d.warmup*factor
	if regular+warmup < .01 {
		return 0, 0
	}
	return regular, warmup
}

func (r *Registry) nextDemandLocked(model string, now time.Time) *modelDemand {
	if r.demand == nil {
		r.demand = map[string]*modelDemand{}
	}
	d := r.demand[model]
	if d == nil {
		d = &modelDemand{}
		r.demand[model] = d
	}
	d.count++
	d.score, d.warmup = d.scores(now, r.planner.cycle)
	d.updated = now
	d.tick = r.demandEpoch.Add(now.Sub(r.demandEpoch).Truncate(r.planner.cycle))
	return d
}

// RecordDemand counts the requested model before waiting for capacity.
// A fallback adds a half-weight signal without contributing to bursts.
func (r *Registry) RecordDemand(model string, latent bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if (r.planner.mode == "simple" || r.planner.mode == "") && r.metrics == nil {
		return
	}
	now := time.Now()
	d := r.nextDemandLocked(model, now)
	if latent {
		d.score += latentWeight
		return
	}
	d.recent = slices.DeleteFunc(d.recent, func(t time.Time) bool { return now.Sub(t) > 10*time.Second })
	d.recent = append(d.recent, now)
	if len(d.recent) > 5 {
		d.recent = d.recent[len(d.recent)-5:]
	}
	increment := 1.
	if len(d.recent) >= 5 {
		increment = 1.5
	}
	d.score += increment
}

// A blocked first placement needs a planner pass. A warm copy or a
// reservation from dispatchWarm already covers the incoming request.
func (r *Registry) hintDemandCycle(model string, w *warmWaiter) {
	if r.planner.mode != "demand" && r.planner.mode != "lru" {
		return
	}
	for _, id := range w.providers {
		if s := r.sessions[id]; s != nil && r.canPlan(s) && r.coversFirstLane(s, model, benchmarkPermit(w.ctx), true) {
			return
		}
	}
	for _, id := range w.providers {
		s := r.sessions[id]
		if s == nil || s.demandWake == nil || !r.canPlan(s) || !slices.Contains(s.Capabilities, model) {
			continue
		}
		r.demandPending = true
		select {
		case s.demandWake <- struct{}{}:
		default:
		}
	}
}

// Coalesced hints start one shared cycle, independent of provider count.
func (r *Registry) applyDemandHint(now time.Time) {
	if !r.demandPending {
		return
	}
	r.demandPending = false
	r.demandEpoch = now
	for _, d := range r.demand {
		d.score, d.warmup = d.scores(now, r.planner.cycle)
		d.score *= cycleDecay
		d.warmup *= cycleDecay
		d.tick = now
	}
}
