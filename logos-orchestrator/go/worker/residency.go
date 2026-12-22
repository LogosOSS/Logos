package worker

import (
	"cmp"
	"encoding/json"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"
)

type residencyPolicy struct {
	mode                            string
	cycle, idle, tenure, coldTenure time.Duration
	replicate, ettft                bool
}

func newResidencyPolicy() residencyPolicy {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_RESIDENCY_POLICY")))
	switch mode {
	case "simple", "demand", "lru":
	case "":
		mode = "simple"
	default:
		log.Print("Invalid LOGOS_RESIDENCY_POLICY, falling back to 'simple'")
		mode = "simple"
	}
	replicate := true
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_REPLICATE_ON_FREE_VRAM"))) {
	case "false", "no", "0":
		replicate = false
	}
	enabled, set := os.LookupEnv("LOGOS_SCHEDULER_ETTFT_ENABLED")
	return residencyPolicy{
		mode: mode, replicate: replicate, ettft: !set || strings.EqualFold(enabled, "true"),
		cycle:      coldSeconds("LOGOS_CAPACITY_CYCLE_S", 10*time.Second),
		idle:       coldSeconds("LOGOS_IDLE_SLEEP_L1_S", 30*time.Minute),
		tenure:     tenureSeconds("LOGOS_LANE_MIN_TENURE_S", 5*time.Second),
		coldTenure: tenureSeconds("LOGOS_LANE_COLD_WAITER_TENURE_S", 15*time.Second),
	}
}

// AutomaticRouting uses the same policy snapshot as peer selection. Simple
// routing only uses readiness to resolve equal classifier weights.
func (r *Registry) AutomaticRouting() (simple, ettft bool) {
	simple = r.planner.mode == "simple" || r.planner.mode == ""
	return simple, !simple && r.planner.ettft
}

type modelDemand struct {
	count   uint64
	score   float64
	updated time.Time
	recent  []time.Time
}

func (d *modelDemand) value(now time.Time, cycle time.Duration) float64 {
	if d == nil || cycle <= 0 {
		return 0
	}
	return d.score * math.Pow(.7, float64(now.Sub(d.updated))/float64(cycle))
}

type laneAge struct {
	model                       string
	loaded, lastUse, sleepSince time.Time
	level                       int
	awaitingServe               bool
}
type residencyAction struct {
	model, lane, target, command string
	targetLane, targetCommand    string
	level                        int
	hostMB                       float64
	drainLoadedAt                time.Time
}
type residencyState struct {
	restarting     map[string]bool
	draining       bool
	waitingForIdle bool
	rows           []coldLane
	profiles       map[string]coldProfile
	ages           map[string]*laneAge
	retry          map[string]time.Time
	action         *residencyAction
}

// A restart excludes the affected lane from serving. Other lanes can still
// serve while planner changes to the node's GPU placement wait for the outcome.
func (s *residencyState) mutating() bool {
	return s.action != nil || len(s.restarting) > 0
}
func (s *residencyState) blocked(lane string) bool {
	return s.restarting[lane] || s.draining && s.action != nil && s.action.lane == lane
}

// A startup can span several status reports, including an engine
// that is running but has not reported its model yet. Count tenure
// from the first report eligible for routing.
func (a *laneAge) observeReadiness(l *laneTelemetry, now time.Time) {
	if l.State == "starting" || l.State == "cold" || l.Cold || l.Sleep == "sleeping" {
		a.awaitingServe = true
	}
	if a.awaitingServe && l.serving() {
		a.loaded, a.lastUse = now, now
		a.awaitingServe = false
	}
}

func (s *residencyState) observe(owner *session, now time.Time) {
	s.rows = nil
	s.profiles = nil
	_ = json.Unmarshal(owner.Runtime["lanes"], &s.rows)
	_ = json.Unmarshal(owner.Runtime["model_profiles"], &s.profiles)
	if s.ages == nil {
		s.ages = map[string]*laneAge{}
	}
	live := map[string]bool{}
	for _, l := range s.rows {
		if l.ID == "" {
			continue
		}
		live[l.ID] = true
		a := s.ages[l.ID]
		if a == nil || a.model != l.Model {
			a = &laneAge{model: l.Model, loaded: now, lastUse: now}
			s.ages[l.ID] = a
		}
		a.observeReadiness(&l.laneTelemetry, now)
		if busyLane(owner, l) {
			a.lastUse = now
		}
		if l.Sleep == "sleeping" {
			if a.sleepSince.IsZero() {
				a.sleepSince = now
				a.level = 1
			}
		} else if !a.sleepSince.IsZero() {
			a.sleepSince = time.Time{}
			a.level = 0
		}
	}
	maps.DeleteFunc(s.ages, func(id string, _ *laneAge) bool { return !live[id] })
	maps.DeleteFunc(s.retry, func(id string, t time.Time) bool { return !live[id] || !now.Before(t) })
}
func busyLane(s *session, l coldLane) bool {
	return s.warm.active[l.ID] > 0 || signalNumber(l.Active) > 0 || signalNumber(l.Backend.Running) > 0 || signalNumber(l.Backend.Waiting) > 0
}
func (s *residencyState) recordUse(id string, now time.Time) {
	if a := s.ages[id]; a != nil {
		a.lastUse = now
	}
}

// RecordDemand counts the requested model before waiting for capacity.
// A fallback adds a half-weight signal without contributing to bursts.
func (r *Registry) RecordDemand(model string, latent bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if (r.planner.mode == "simple" || r.planner.mode == "") && r.metrics == nil {
		return
	}
	if r.demand == nil {
		r.demand = map[string]*modelDemand{}
	}
	d := r.demand[model]
	if d == nil {
		d = &modelDemand{}
		r.demand[model] = d
	}
	d.count++
	now := time.Now()
	score := d.value(now, r.planner.cycle)
	d.updated = now
	if latent {
		d.score = score + 0.5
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
	d.score = score + increment
}
func (s *residencyState) lane(id string) (coldLane, bool) {
	for _, l := range s.rows {
		if l.ID == id {
			return l, true
		}
	}
	return coldLane{}, false
}
func (r *Registry) waitingOn(provider int64, model string) (int, time.Time) {
	var first time.Time
	n := 0
	for _, w := range r.warmQueue[model] {
		if w.ctx.Err() != nil || !slices.Contains(w.providers, provider) {
			continue
		}
		n++
		if first.IsZero() || w.arrived.Before(first) {
			first = w.arrived
		}
	}
	return n, first
}
func (r *Registry) residencyLoop(s *session) {
	tick := time.NewTicker(r.planner.cycle)
	defer tick.Stop()
	for {
		select {
		case <-s.life.Done():
			return
		case <-tick.C:
		case <-s.restoreWake:
		}
		r.reconcileLockedLanes(s)
		r.mu.Lock()
		start := time.Now()
		r.residencyCycle(s, start)
		if r.metrics != nil {
			r.metrics.cycle.Observe(time.Since(start).Seconds())
		}
		r.mu.Unlock()
	}
}
func (r *Registry) residencyCycle(s *session, now time.Time) {
	if !r.canPlan(s) || s.cold != nil || s.residency.mutating() {
		return
	}
	maps.DeleteFunc(r.demand, func(_ string, d *modelDemand) bool {
		return now.Sub(d.updated) > time.Hour && d.value(now, r.planner.cycle) < .01
	})
	models := make([]string, 0, len(r.warmQueue))
	for model := range r.warmQueue {
		if !slices.Contains(s.Capabilities, model) {
			continue
		}
		if n, _ := r.waitingOn(s.Provider, model); n > 0 {
			models = append(models, model)
		}
	}
	slices.SortFunc(models, func(a, b string) int {
		qa, ta := r.waitingOn(s.Provider, a)
		qb, tb := r.waitingOn(s.Provider, b)
		if r.planner.mode != "simple" {
			aa := float64(qa)*0.5 + r.demand[a].value(now, r.planner.cycle)
			bb := float64(qb)*0.5 + r.demand[b].value(now, r.planner.cycle)
			if c := cmp.Compare(bb, aa); c != 0 {
				return c
			}
		}
		return cmp.Or(ta.Compare(tb), cmp.Compare(a, b))
	})
	for _, model := range models {
		if r.planner.mode == "simple" && !slices.ContainsFunc(r.warmQueue[model], func(w *warmWaiter) bool {
			return w.ctx.Err() == nil && slices.Contains(w.providers, s.Provider) && !r.hasReadyCopy(w, model)
		}) {
			continue
		}
		if s.coldPlan(model) != nil {
			r.wakeScheduler()
			return
		}
		if a := r.reclaim(s, model, now, false); a != nil {
			r.beginResidency(s, a)
			return
		}
	}
	if r.maybeReplicate(s, now) {
		return
	}
	if a := r.idleSleep(s, now); a != nil {
		r.beginResidency(s, a)
	}
}
func (r *Registry) canPlan(s *session) bool {
	active, err := r.active(s.Provider)
	return err == nil && active == s && s.HasStatus && !s.calibrating && s.warm.healthy && !r.cordonedLocked(s.Provider) && r.ColdGuards != nil && !r.coldDisabled
}
func (r *Registry) idleSleep(s *session, now time.Time) *residencyAction {
	if !s.actions["sleep_lane"] {
		return nil
	}
	usable := 0
	for _, l := range s.residency.rows {
		if l.State != "stopped" && l.State != "error" && l.State != "cold" {
			usable++
		}
	}
	if usable <= 1 {
		return nil
	}
	for _, l := range s.residency.rows {
		a := s.residency.ages[l.ID]
		queued, _ := r.waitingOn(s.Provider, l.Model)
		if r.benchmarkHeldLocked(s.Provider, l.Model, l.ID) || a == nil || l.Cold || l.Transition != "" || !l.SleepEnabled || busyLane(s, l) || queued > 0 || now.Before(s.residency.retry[l.ID]) {
			continue
		}
		level := 0
		if l.Sleep == "sleeping" && a.level < 2 && !a.sleepSince.IsZero() && now.Sub(a.sleepSince) >= 24*time.Hour {
			level = 2
		} else if (l.State == "loaded" || l.State == "running") && (l.Sleep == "awake" || l.Sleep == "unknown") && now.Sub(a.lastUse) >= r.planner.idle {
			level = 1
		}
		if level > 0 && canSleep(s, l, level) {
			return &residencyAction{model: l.Model, lane: l.ID, command: "sleep_lane", level: level}
		}
	}
	return nil
}
func canSleep(s *session, l coldLane, level int) bool {
	var host struct {
		Source    string  `json:"source"`
		Available float64 `json:"available_mb"`
	}
	if json.Unmarshal(s.Runtime["host_memory"], &host) != nil || host.Source == "" || host.Source == "unavailable" {
		return true
	}
	p := s.residency.profiles[l.Model]
	var cost = 4096.
	transient := p.SleepL1
	if level == 2 {
		transient = p.SleepL2
		if p.Disk > 0 {
			cost = float64(p.Disk) / (1 << 20)
		}
	}
	if transient != nil {
		cost = *transient
	}
	return host.Available >= 4096+max(cost, p.HostResidual-l.Host)
}
func (s *session) desiredLaneSet(remove string, add map[string]any) ([]any, bool) {
	runtime := s.Runtime
	var lanes []coldLane
	if json.Unmarshal(runtime["lanes"], &lanes) != nil {
		return nil, false
	}
	out := make([]any, 0, len(lanes)+1)
	for _, l := range lanes {
		if l.ID == remove || s.deletedLane(l) {
			continue
		}
		if l.ID == "" || l.Config == nil {
			return nil, false
		}
		c := maps.Clone(l.Config)
		c["lane_id"] = l.ID
		out = append(out, c)
	}
	if add != nil {
		out = append(out, add)
	}
	return out, true
}
