package worker

import (
	"cmp"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"time"
)

// A replica may use idle cards only, even when a busy card still reports
// enough free memory to fit another lane.
func (p *placement) spareGPUs(s *session) bool {
	occupied := map[int]bool{}
	for _, l := range p.rows {
		if l.ID == "" || l.Model == "" || l.Transition != "" || l.State == "starting" {
			return false
		}
		if (l.Sleep == "sleeping" || l.State == "cold" || l.State == "stopped") && !s.lockUpdates[l.ID].held && !time.Now().Before(s.restoreRetry[l.ID]) {
			continue
		}
		ids, ok := gpuSelector(cmp.Or(l.Occupied, l.Effective, l.GPUs))
		if !ok || len(ids) == 0 {
			return false
		}
		for _, id := range ids {
			occupied[id] = true
		}
	}
	p.summary.Devices = slices.DeleteFunc(p.summary.Devices, func(d coldDevice) bool { return occupied[d.Extra.Index] })
	return len(p.summary.Devices) > 0
}

func (r *Registry) activationSeconds(id int64, model string, profile coldProfile, wake bool) float64 {
	tier, calibrated, fallback := "cold", profile.ColdSeconds, 45.
	if wake {
		tier, calibrated, fallback = "sleeping", profile.WakeSeconds, 2.5
	}
	if v := r.latency[latencyKey{model, id, tier}]; v.count > 0 && v.seconds > 0 {
		return v.seconds
	}
	if calibrated > 0 {
		return calibrated
	}
	return fallback
}

func (r *Registry) firstLanePending(id int64, model string) bool {
	for other, queue := range r.warmQueue {
		if other == model {
			continue
		}
		for _, w := range queue {
			if w.ctx.Err() == nil && slices.Contains(w.providers, id) && !r.hasReadyCopy(w, other) {
				return true
			}
		}
	}
	return false
}
func (r *Registry) hasReadyCopy(w *warmWaiter, model string) bool {
	for _, pid := range w.providers {
		peer, err := r.active(pid)
		if err != nil || !r.canPlan(peer) || !r.benchmarkAllows(peer, model, "", benchmarkPermit(w.ctx)) {
			continue
		}
		for _, lane := range peer.warm.lanes {
			if lane.model == model && !peer.residency.blocked(lane.id) && r.benchmarkAllows(peer, model, lane.id, benchmarkPermit(w.ctx)) {
				return true
			}
		}
	}
	return false
}

func (r *Registry) simpleTarget(s *session, model string, now time.Time) bool {
	if s == nil || !r.canPlan(s) || s.cold != nil && s.cold != s.extra || s.residency.action != nil || s.lockUpdates["*"].held {
		return false
	}
	if engineTime(s, now).IsZero() || now.Before(r.coldCooldown[coldKey{s.Provider, model}]) || r.benchmarkHeldLocked(s.Provider, model, "") {
		return false
	}
	return !r.firstLanePending(s.Provider, model)
}

type replicaOption struct {
	target *session
	plan   *coldProposal
	ratio  float64
}

func (r *Registry) simpleOption(s *session, model string, c contention, now time.Time) replicaOption {
	var best replicaOption
	if c.seconds <= 0 || !r.simpleTarget(s, model, now) {
		return best
	}
	p := placementFor(s, model)
	if p == nil || !p.spareGPUs(s) {
		return best
	}
	consider := func(proposal *coldProposal, cost float64) {
		if proposal == nil || cost > c.seconds || best.plan != nil && cost >= best.ratio*c.seconds {
			return
		}
		if now.Before(s.residency.retry[proposal.lane]) || !s.actions[r.replicaCommand(proposal)] || s.lockUpdates[proposal.lane].held || r.benchmarkHeldLocked(s.Provider, model, proposal.lane) {
			return
		}
		best = replicaOption{s, proposal, cost / c.seconds}
	}
	for _, row := range p.rows {
		if row.Model != model || row.Sleep != "sleeping" {
			continue
		}
		window := cmp.Or(reportedTokens(row.Backend.Length), reportedTokens(row.Length), p.profile.MaxContext)
		if window > 0 && window < c.tokens {
			continue
		}
		consider(p.summary.wakePlan(model, []coldLane{row}, p.profile, p.mem), r.activationSeconds(s.Provider, model, p.profile, true))
	}
	consider(p.replicaLoad(s, model, c.tokens), r.activationSeconds(s.Provider, model, p.profile, false))
	return best
}

func (p *placement) replicaLoad(s *session, model string, tokens int) *coldProposal {
	var limit int
	_ = json.Unmarshal(s.Runtime["max_lanes"], &limit)
	if limit > 0 && len(p.rows) >= limit {
		return nil
	}
	proposal := p.summary.loadPlan(s.Runtime, model, p.profile, p.mem)
	if proposal == nil {
		return nil
	}
	config, _ := proposal.params["vllm_config"].(map[string]any)
	window := cmp.Or(int(num(config["max_model_len"])), p.profile.MaxContext)
	if window > 0 && window < tokens {
		return nil
	}
	if slices.ContainsFunc(p.rows, func(l coldLane) bool { return l.Model == model || l.ID == proposal.lane }) {
		assignReplicaID(proposal, p.rows)
	}
	return proposal
}

// Evaluate the whole set under Registry.mu so independent worker timers
// cannot spend the same contention twice or activate two copies at once.
func (r *Registry) chooseSimpleReplica(now time.Time) replicaOption {
	var best replicaOption
	if !r.planner.replicate {
		return best
	}
	loads := r.measuredLoads(now, nil)
	if r.pressure == nil {
		r.pressure = map[string]*pressureWindow{}
	}
	maps.DeleteFunc(r.pressure, func(model string, _ *pressureWindow) bool { return len(loads[model]) == 0 })
	for _, model := range slices.Sorted(maps.Keys(loads)) {
		window := r.pressure[model]
		if window == nil {
			window = &pressureWindow{}
			r.pressure[model] = window
		}
		rates := window.observe(loads[model], r.warmQueue[model])
		for _, id := range slices.Sorted(maps.Keys(rates)) {
			target := r.sessions[id]
			if target == nil || target.cold != nil {
				continue
			}
			candidate := r.simpleOption(target, model, rates[id], now)
			if candidate.plan != nil && (best.plan == nil || candidate.ratio < best.ratio) {
				best = candidate
			}
		}
	}
	return best
}

func (r *Registry) stillWantsSimple(s *session, p *coldProposal) bool {
	window := s.extraWindow
	if !r.planner.replicate || window == nil {
		return false
	}
	// The operator lock check runs outside the registry mutex. Recheck the
	// observed lanes, bookings and queue before actually issuing the command.
	now := time.Now()
	lanes := r.measuredLoads(now, p)[p.model]
	if len(lanes) != len(window.stamps) {
		return false
	}
	for _, l := range lanes {
		if _, ok := window.stamps[l.key]; !ok {
			return false
		}
	}
	basis := pressureWindow{history: window.baseline}
	live := basis.rates(lanes, r.warmQueue[p.model])[s.Provider]
	if live.rate <= 0 {
		return false
	}
	live.seconds = window.previous[s.Provider].seconds
	current := r.simpleOption(s, p.model, live, now)
	return reflect.DeepEqual(current.plan, p)
}
