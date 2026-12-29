package worker

import (
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

type evictionPolicy struct {
	v2, replicasFirst, defaultWakeRatio bool
	loadRatio, wakeRatio                float64
}

func newEvictionPolicy() evictionPolicy {
	raw, set := os.LookupEnv("LOGOS_EVICTION_GATE_V2")
	replicas := strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_REPLICA_FIRST_EVICTION")))
	return evictionPolicy{
		replicasFirst:    !slices.Contains([]string{"0", "false", "no"}, replicas),
		v2:               !set || slices.Contains([]string{"1", "true", "yes"}, strings.ToLower(strings.TrimSpace(raw))),
		loadRatio:        numberSetting("LOGOS_LOAD_COMPETITIVE_RATIO", 2),
		defaultWakeRatio: strings.TrimSpace(os.Getenv("LOGOS_WAKE_COMPETITIVE_RATIO")) == "",
		wakeRatio:        numberSetting("LOGOS_WAKE_COMPETITIVE_RATIO", 1.5),
	}
}

func (p residencyPolicy) competitiveEviction() bool { return p.mode == "demand" && p.eviction.v2 }

// Count engine work on every local copy. Scheduler waiters are already
// scoped to this provider and exclude canceled requests.
func (s *session) evictionDepth(model string, queued int) int {
	for _, row := range s.residency.rows {
		if row.Model == model {
			queued += int(signalNumber(row.Active)) + int(signalNumber(row.Backend.Waiting))
		}
	}
	return queued
}

func (r *Registry) evictionScore(s *session, model string, queued int, now time.Time) float64 {
	return r.demand[model].value(now, r.planner.cycle) + .5*float64(s.evictionDepth(model, queued))
}

// A high score protects a resident from a full unload. When sleep is
// unsupported a sustained wait may relax the score floor, but never
// displace queued work or bypass the competitive ratio.
func (r *Registry) mayStopIdle(s *session, v victim, target string, now time.Time) bool {
	if v.busy || s.residency.committedDrain(v.lane, target) {
		return true
	}
	queued, _ := r.waitingOn(s.Provider, v.lane.Model)
	if s.evictionDepth(v.lane.Model, queued) != 0 {
		return false
	}
	return r.planner.mode == "simple" || v.score < 1 || r.waitedForReload(s, target, v.lane, now)
}

// Let ordinary placement try first. A request still blocked after two
// full exchanges (start the target, restore the victim) risks starvation
// as smaller models repeatedly fill each newly freed device.
func (r *Registry) waitedForReload(s *session, target string, lane coldLane, now time.Time) bool {
	if !r.planner.competitiveEviction() || lane.SleepEnabled || lane.Sleep == "sleeping" {
		return false
	}
	load := r.activationSeconds(s.Provider, target, s.residency.profiles[target], false)
	restore := r.activationSeconds(s.Provider, lane.Model, s.residency.profiles[lane.Model], false)
	budget := 2 * max(load+restore, r.planner.coldTenure.Seconds())
	for _, w := range r.warmQueue[target] {
		if !w.arrived.IsZero() && now.Sub(w.arrived).Seconds() >= budget && benchmarkPermit(w.ctx) == nil && r.needsReclaim(s, target, w, now) {
			return true
		}
	}
	return false
}

// A wake is tied to specific GPUs. A new lane may instead require a
// free slot even when all of its chosen devices already have space.
func (s *residencyState) placementSteps(steps []reclaimStep, plan *coldProposal) []reclaimStep {
	if plan.action != "wake_lane" {
		return steps
	}
	lane, ok := s.lane(plan.lane)
	if !ok {
		return nil
	}
	ids, ok := lane.gpuIDs()
	if !ok {
		return nil
	}
	if ids == nil {
		return steps
	}
	var relevant []reclaimStep
	for _, step := range steps {
		if slices.ContainsFunc(step.gpus, func(id int) bool { return slices.Contains(ids, id) }) {
			relevant = append(relevant, step)
		}
	}
	return relevant
}

func (summary *coldDevices) creditStep(step reclaimStep) {
	for i := range summary.Devices {
		d := &summary.Devices[i]
		if slices.Contains(step.gpus, d.Extra.Index) {
			add := min(step.releasePerGPU, max(0, d.Total-d.Free))
			d.Free += add
			summary.Free += add
		}
	}
}

// A multi-GPU model can fit on some of its devices before any eviction.
// Drop redundant steps, least preferred first, using the real placement
// checks so only lanes needed to cover the deficit contribute demand.
func (s *session) neededSteps(steps []reclaimStep, plan *coldProposal, p *placement) []reclaimStep {
	if len(steps) < 2 || !steps[0].action.drainLoadedAt.IsZero() {
		return steps
	}
	for i := len(steps) - 1; i >= 0 && len(steps) > 1; i-- {
		summary := p.summary
		summary.Devices = slices.Clone(summary.Devices)
		rows := slices.Clone(p.rows)
		for j, step := range steps {
			if j == i {
				continue
			}
			summary.creditStep(step)
			if step.action.command == "delete_lane" {
				rows = slices.DeleteFunc(rows, func(row coldLane) bool { return row.ID == step.action.lane })
			}
		}
		candidate := availablePlacement(s.Runtime, summary, rows, plan.model, p.profile, p.mem, false)
		if candidate != nil && candidate.lane == plan.lane && candidate.action == plan.action {
			steps = slices.Delete(steps, i, i+1)
		}
	}
	return steps
}

// A queued target bypasses the ratio only if every displaced lane
// falls below the floor. Otherwise it must beat the sum of their scores.
func (r *Registry) selectReclaim(s *session, steps []reclaimStep, plan *coldProposal, p *placement, now time.Time, estimate bool) *residencyAction {
	if estimate {
		return r.estimatedReclaim(s, steps, plan, p, now)
	}
	if !r.planner.competitiveEviction() {
		return s.residency.firstReclaim(steps, plan)
	}
	steps = s.neededSteps(s.residency.placementSteps(steps, plan), plan, p)
	if len(steps) == 0 {
		return nil
	}
	next := &steps[0].action
	if !next.drainLoadedAt.IsZero() {
		return next
	}
	// A later status can lag behind a deletion. Only accelerate a second
	// stop if this plan already needed that specific idle copy.
	if len(steps) > 1 {
		second := steps[1].action
		if second.command == "delete_lane" && second.drainLoadedAt.IsZero() {
			next.nextLane, next.nextModel = second.lane, second.model
		}
	}
	var peak, sum float64
	for _, step := range steps {
		if step.action.drainLoadedAt.IsZero() {
			peak = max(peak, step.score)
			sum += step.score
		}
	}
	floor, ratio := 1., r.planner.eviction.loadRatio
	if plan.action == "wake_lane" {
		floor, ratio = .5, r.planner.eviction.wakeRatio
	}
	queued, _ := r.waitingOn(s.Provider, plan.model)
	score := r.evictionScore(s, plan.model, queued, now)
	if queued > 0 && peak < floor || score > sum*ratio {
		return next
	}
	// A multi-device wake can wait for several residents to go idle at
	// once. After a sustained wait, require a strict win over the combined
	// pressure, but no extra margin. Never relax a drain or a full unload.
	if !r.planner.eviction.defaultWakeRatio || plan.action != "wake_lane" || p.profile.TP < 2 || score <= sum || slices.ContainsFunc(steps, func(step reclaimStep) bool {
		return step.action.command != "sleep_lane" || !step.action.drainLoadedAt.IsZero()
	}) {
		return nil
	}
	budget := max(4*r.planner.cycle, 2*r.planner.coldTenure)
	for _, w := range r.warmQueue[plan.model] {
		if !w.arrived.IsZero() && now.Sub(w.arrived) >= budget && benchmarkPermit(w.ctx) == nil &&
			r.benchmarkAllows(s, plan.model, plan.lane, nil) && r.needsReclaim(s, plan.model, w, now) {
			return next
		}
	}
	return nil
}

// The controller releases lanes sequentially. Every required step
// contributes its own drain time and unload overhead.
func (r *Registry) estimatedReclaim(s *session, steps []reclaimStep, plan *coldProposal, p *placement, now time.Time) *residencyAction {
	steps = s.neededSteps(s.residency.placementSteps(steps, plan), plan, p)
	if len(steps) == 0 {
		return nil
	}
	next := steps[0].action
	next.reclaimSeconds = estimateReclaimCost(steps)
	if _, first := r.waitingOn(s.Provider, plan.model); !first.IsZero() {
		// Busy victims can be decoding concurrently. The oldest target waiter
		// provides evidence of a stall, not an additional batch of work.
		for _, step := range steps {
			next.stallSeconds = max(next.stallSeconds, r.drainStall(s, step.action, now))
		}
		next.stallSeconds = min(next.stallSeconds, max(0, now.Sub(first).Seconds()))
	}
	return &next
}

// A reclaim estimate costs at least one unload, even without visible
// siblings. Only a feasible plan can authorize an eviction.
func estimateReclaimCost(steps []reclaimStep) float64 {
	var total float64
	for _, step := range steps {
		total += step.action.reclaimSeconds
	}
	return max(idleReclaimSeconds, total)
}

func (s *session) oldestBooking(lane, model string) time.Time {
	var oldest time.Time
	for lease, start := range s.warm.started[lane] {
		if lease.model == model && !start.IsZero() && (oldest.IsZero() || start.Before(oldest)) {
			oldest = start
		}
	}
	return oldest
}

// A long-running lease can survive many median service intervals. Use its
// age as a conservative residual estimate, limited by a full context at the
// observed decode rate. The window is a proxy, not a known output length.
func (r *Registry) drainStall(s *session, victim residencyAction, now time.Time) float64 {
	oldest := s.oldestBooking(victim.lane, victim.model)
	if oldest.IsZero() {
		return 0
	}
	elapsed := now.Sub(oldest).Seconds()
	// The stored ttft intercept comes from the time-per-output-token histogram.
	step := r.latency[latencyKey{victim.model, s.Provider, "ttft"}].seconds
	for _, l := range s.warm.lanes {
		if l.id == victim.lane && l.model == victim.model && elapsed > l.service && step > 0 && l.window > 0 {
			horizon := float64(l.window) * step
			if !math.IsInf(horizon, 0) {
				return max(0, min(elapsed, horizon-elapsed))
			}
		}
	}
	return 0
}
