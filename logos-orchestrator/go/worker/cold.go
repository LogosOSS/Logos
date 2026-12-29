package worker

import (
	"context"
	"errors"
	"log"
	"maps"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ColdGuardStore protects automatic mutations against operator lane/worker
// locks and unfinished nightly recovery, including after a controller restart.
type ColdGuardStore interface {
	ColdAllowed(context.Context, int64, string, string, bool) (bool, error)
}

func (p Postgres) ColdAllowed(ctx context.Context, provider int64, model, lane string, replace bool) (bool, error) {
	var allowed bool
	err := p.DB.QueryRowContext(ctx, `SELECT NOT EXISTS (
        SELECT FROM lane_locks WHERE provider_id=$1 AND locked AND lane_id IN ('*',$3)
    ) AND NOT EXISTS (
        SELECT FROM nightly_benchmarks WHERE recovery->>'provider_id'=$4
          AND ($5 OR coalesce(recovery->>'model_scoped','false')!='true' OR coalesce(recovery->>'model','')=''
               OR recovery->>'model'=$2 OR recovery->>'lane_id'=$3)
    )`, provider, model, lane, strconv.FormatInt(provider, 10), replace).Scan(&allowed)
	return allowed, err
}

// A warm lock permits waking its own sleeping lane. Both a waiting
// request and the reclaim preceding its wake must check that same lock.
// Victims, new loads and replacements always use the stricter guard.
func (r *Registry) targetAllowed(ctx context.Context, s *session, model, lane, command string) (bool, error) {
	if command != "wake_lane" {
		return r.ColdGuards.ColdAllowed(ctx, s.Provider, model, lane, r.coldApply && command == "add_lane")
	}
	r.mu.Lock()
	lock := s.lockUpdates[lane]
	blocked := s.lockUpdates["*"].held || lock.held && r.benchmarkHeldLocked(s.Provider, model, lane)
	l, found := s.residency.lane(lane)
	r.mu.Unlock()
	if blocked {
		return false, nil
	}
	if !lock.held {
		return r.ColdGuards.ColdAllowed(ctx, s.Provider, model, lane, false)
	}
	store, ok := r.ColdGuards.(restoreStore)
	if !ok || !found || l.Model != model || l.Sleep != "sleeping" || l.Config["model"] != model {
		return false, nil
	}
	cfg := maps.Clone(l.Config)
	cfg["lane_id"] = lane
	held, err := store.restoreStillHeld(ctx, s.Provider, &restoreWork{id: lane, model: model, lock: lane, command: command, revision: lock.revision, config: cfg})
	r.mu.Lock()
	defer r.mu.Unlock()
	return held && s.lockUpdates[lane] == lock && !s.lockUpdates["*"].held && !r.benchmarkHeldLocked(s.Provider, model, lane), err
}

type coldKey struct {
	provider int64
	model    string
}
type coldCache struct {
	epoch int
	plans map[string]*coldProposal
}

// Hints and replicas may only use placements meeting the preferred window.
// Keep a single cached result per status, including failed placements.
func (s *session) coldPlan(model string) *coldProposal {
	p := s.requestPlan(model)
	if p != nil && p.belowFloor > 0 {
		return nil
	}
	return p
}

func (s *session) requestPlan(model string) *coldProposal {
	if s.coldCache.epoch != s.statuses || s.coldCache.plans == nil {
		s.coldCache = coldCache{s.statuses, map[string]*coldProposal{}}
	}
	if p, exists := s.coldCache.plans[model]; exists {
		return p
	}
	// Cache negative placements only for models the worker advertises.
	// Unknown names would otherwise grow the map until the next status.
	if !slices.Contains(s.Capabilities, model) {
		return nil
	}
	p := planCold(s, model)
	s.coldCache.plans[model] = p
	return p
}

// A reservation is tied to one socket. A second request shares its pending
// load, and a different model cannot spend the same idle GPU or host RAM.
func (r *Registry) startColdLocked(model string, w *warmWaiter) {
	if r.ColdGuards == nil || r.coldDisabled || w.ctx.Err() != nil {
		return
	}
	chosen, best := r.queuedColdCandidate(model, w)
	if chosen != nil {
		chosen.cold = best
		go r.runCold(chosen, best)
	}
}

func (r *Registry) queuedColdCandidate(model string, w *warmWaiter) (*session, *coldProposal) {
	if r.awaitingAdmissionStatus(model, w) {
		return nil, nil
	}
	providers, permit := w.providers, benchmarkPermit(w.ctx)
	for _, id := range providers {
		s, err := r.active(id)
		if err != nil || !s.HasStatus || s.calibrating || !slices.Contains(s.Capabilities, model) || !s.warm.healthy || r.cordonedLocked(id) || !r.benchmarkAllows(s, model, "", permit) {
			continue
		}
		if r.coversFirstLane(s, model, permit, r.planner.mode == "simple" || len(r.warmQueue[model]) == 0) {
			return nil, nil
		}
	}
	var best *coldProposal
	var chosen *session
	for _, id := range providers {
		s, err := r.active(id)
		if err != nil || !s.HasStatus || s.cold != nil || s.calibrating || !slices.Contains(s.Capabilities, model) || !s.warm.healthy || r.cordonedLocked(id) || time.Now().Before(r.coldCooldown[coldKey{id, model}]) {
			continue
		}
		p := s.requestPlan(model)
		if p != nil && p.belowFloor > 0 && !r.hasWaitingRequest(model, id) {
			continue
		}
		if p == nil || !s.allowsPlacement(p) || !r.benchmarkAllows(s, model, p.lane, permit) {
			continue
		}
		if !s.actions[r.replicaCommand(p)] {
			continue
		}
		if r.deferPeerExpansion(s, model, w, time.Now()) {
			continue
		}
		if best == nil || p.preferredOver(best, id, chosen.Provider) {
			best, chosen = p, s
		}
	}
	return chosen, best
}

func (p *coldProposal) preferredOver(other *coldProposal, provider, otherProvider int64) bool {
	if p.action != other.action {
		return p.action == "wake_lane"
	}
	if (p.belowFloor > 0) != (other.belowFloor > 0) {
		return p.belowFloor == 0
	}
	return provider < otherProvider
}

func (r *Registry) hasWaitingRequest(model string, provider int64) bool {
	return slices.ContainsFunc(r.warmQueue[model], func(w *warmWaiter) bool {
		return w.ctx.Err() == nil && slices.Contains(w.providers, provider)
	})
}

func (r *Registry) stillNeedsCold(s *session, p *coldProposal) bool {
	if s.lockUpdates["*"].held || r.sessions[s.Provider] != s || s.cold != p || s.calibrating || !slices.Contains(s.Capabilities, p.model) || r.cordonedLocked(s.Provider) || !s.warm.healthy {
		return false
	}
	if s.extra == p {
		return r.stillWantsReplica(s, p)
	}
	// The triggering waiter may have canceled during the external guard.
	// An unrelated or deferred waiter cannot authorize this placement.
	needed := slices.ContainsFunc(r.warmQueue[p.model], func(w *warmWaiter) bool {
		return w.ctx.Err() == nil && slices.Contains(w.providers, s.Provider) && r.benchmarkAllows(s, p.model, p.lane, benchmarkPermit(w.ctx)) && !r.deferPeerExpansion(s, p.model, w, time.Now())
	})
	if !needed && (p.belowFloor > 0 || r.benchmarkHeldLocked(s.Provider, p.model, p.lane) || !r.hintWantsLocked(p, s.Provider)) {
		return false
	}
	current := s.requestPlan(p.model)
	return current != nil && current.belowFloor == p.belowFloor && s.allowsPlacement(p) && s.recheckLoad(p, current)
}

type coldOutcome uint8

const (
	coldSuperseded coldOutcome = iota
	coldFailed
	coldReady
)

func (r *Registry) runCold(s *session, p *coldProposal) {
	ctx, cancel := context.WithTimeout(s.life, 30*time.Minute)
	defer cancel()
	outcome := r.executeCold(ctx, s, p)

	r.mu.Lock()
	defer r.mu.Unlock()
	if s.cold != p {
		return
	}
	s.releaseLoad(p)
	if s.extra == p {
		s.extra = nil
		s.extraWindow = nil
	} else if outcome == coldReady && p.action == "wake_lane" && r.planner.mode != "simple" {
		r.afterQueuedWake(s, p)
	}
	if outcome == coldFailed && r.sessions[s.Provider] == s {
		now := time.Now()
		maps.DeleteFunc(r.coldCooldown, func(_ coldKey, until time.Time) bool { return !now.Before(until) })
		cool := r.coldLoadDelay
		if p.action == "wake_lane" {
			cool = r.coldWakeDelay
			r.holdCold(s, p.model, now, cool)
		} else {
			r.markFailedLoad(s, p.model, p.lane, now)
		}
		time.AfterFunc(cool, func() { r.mu.Lock(); defer r.mu.Unlock(); r.wakeScheduler() })
	}
	r.wakeScheduler()
}

// Superseded plans release their reservation without a cooldown. Only
// a confirmed runtime status can trigger a follow-up wake.
func (r *Registry) executeCold(ctx context.Context, s *session, p *coldProposal) coldOutcome {
	allowed, err := r.targetAllowed(ctx, s, p.model, p.lane, p.action)
	if err != nil || !allowed {
		return coldFailed
	}
	action, params := p.action, p.params
	if action == "add_lane" && r.coldApply {
		action = "apply_lanes"
		r.mu.Lock()
		rows, valid := s.desiredLaneSet("", p.params)
		r.mu.Unlock()
		if !valid {
			return coldFailed
		}
		params = map[string]any{"lanes": rows}
	}
	reply, err := r.commandObserved(ctx, s.Provider, action, params, s, func() bool {
		if action == "apply_lanes" {
			rows, valid := s.desiredLaneSet("", p.params)
			if !valid || !reflect.DeepEqual(rows, params["lanes"]) {
				return false
			}
		}
		return r.stillNeedsCold(s, p)
	}, func() {
		if p.belowFloor > 0 {
			config, _ := p.params["vllm_config"].(map[string]any)
			log.Printf("warning: queued load uses max_model_len=%v below the preferred context of %d tokens", config["max_model_len"], p.belowFloor)
		}
	})
	if errors.Is(err, errColdSuperseded) {
		return coldSuperseded
	}
	if err != nil || !reply.Success {
		log.Printf("worker %d %s %s failed: %v %s", s.Provider, action, p.lane, err, reply.Error)
		return coldFailed
	}
	if r.waitForCold(ctx, s, p) != nil {
		return coldFailed
	}
	metric := "load"
	if p.action == "wake_lane" {
		metric = "wake"
	}
	r.recordLoad(s, p.model, metric)
	return coldReady
}

func (r *Registry) waitForCold(ctx context.Context, s *session, p *coldProposal) error {
	// The command reply can acknowledge a still-starting engine. Wait for a
	// published, routable status on this socket before releasing the reservation.
	for {
		r.mu.Lock()
		ready := slices.ContainsFunc(s.warm.lanes, func(l warmLane) bool { return l.id == p.lane && l.model == p.model })
		closed := !s.ownsLoad(p) || s.deletedModels[p.model]
		l, exists := s.residency.lane(p.lane)
		failed := exists && l.State == "error"
		if r.warmChanged == nil {
			r.warmChanged = make(chan struct{})
		}
		changed := r.warmChanged
		r.mu.Unlock()
		if ready {
			return nil
		}
		if failed {
			return errors.New("worker reported a failed lane")
		}
		if closed {
			return errors.New("worker did not complete the lane load")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}

var errColdSuperseded = errors.New("cold placement superseded")

func coldSeconds(key string, fallback time.Duration) time.Duration {
	return plannerSeconds(key, fallback, false)
}

func tenureSeconds(key string, fallback time.Duration) time.Duration {
	return plannerSeconds(key, fallback, true)
}

func plannerSeconds(key string, fallback time.Duration, allowZero bool) time.Duration {
	v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(key)), 64)
	if err == nil && v == 0 && allowZero {
		return 0
	}
	if err != nil || !(v > 0) || v > float64((1<<63-1)/time.Second) {
		return fallback
	}
	value := time.Duration(v * float64(time.Second))
	if value <= 0 {
		return fallback
	}
	return value
}
func (r *Registry) configureCold() {
	enable, present := os.LookupEnv("LOGOS_CAPACITY_PLANNER_ENABLED")
	r.coldDisabled = present && !strings.EqualFold(strings.TrimSpace(enable), "true")
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_USE_ADDITIVE_LOADS"))) {
	case "false", "0", "off", "no":
		r.coldApply = true
	}
	r.coldLoadDelay = coldSeconds("LOGOS_LOAD_FAILURE_COOLDOWN_S", 120*time.Second)
	r.coldWakeDelay = coldSeconds("LOGOS_WAKE_FAILURE_COOLDOWN_S", 15*time.Second)
}
