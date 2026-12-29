package worker

import (
	"cmp"
	"encoding/json"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
)

type residencyPolicy struct {
	eviction                        evictionPolicy
	mode                            string
	cycle, idle, tenure, coldTenure time.Duration
	replicate, dedup, ettft         bool
}

func plannerDefaultOn(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "false", "no", "0":
		return false
	default:
		return true
	}
}

func newResidencyPolicy() residencyPolicy {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_RESIDENCY_POLICY")))
	switch mode {
	case "simple", "demand", "lru":
	default:
		if mode != "" {
			log.Print("Invalid LOGOS_RESIDENCY_POLICY, falling back to 'demand'")
		}
		mode = "demand"
	}
	enabled, set := os.LookupEnv("LOGOS_SCHEDULER_ETTFT_ENABLED")
	return residencyPolicy{
		eviction:   newEvictionPolicy(),
		mode:       mode,
		replicate:  plannerDefaultOn("LOGOS_REPLICATE_ON_FREE_VRAM"),
		dedup:      plannerDefaultOn("LOGOS_PLANNER_CROSS_PROVIDER_DEDUP"),
		ettft:      !set || strings.EqualFold(enabled, "true"),
		cycle:      coldSeconds("LOGOS_CAPACITY_CYCLE_S", 10*time.Second),
		idle:       plannerSeconds("LOGOS_IDLE_SLEEP_L1_S", 30*time.Minute, true),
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

type laneAge struct {
	model                       string
	loaded, lastUse, sleepSince time.Time
	level                       int
	awaitingServe, busy         bool
}
type residencyAction struct {
	// Populated only by the read-only simulation of a complete reclaim plan.
	reclaimSeconds, stallSeconds float64
	model, lane, target, command string
	targetLane, targetCommand    string
	nextLane, nextModel          string
	level                        int
	hostMB                       float64
	drainLoadedAt                time.Time
	manualDrainModel             string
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
	followupDelete *residencyAction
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

// Report a newly idle serving lane only once per busy interval. A new lane
// or a model substitution must not manufacture a capacity transition.
func (s *residencyState) observe(owner *session, now time.Time) bool {
	s.rows = nil
	s.profiles = nil
	_ = json.Unmarshal(owner.Runtime["lanes"], &s.rows)
	_ = json.Unmarshal(owner.Runtime["model_profiles"], &s.profiles)
	return s.observeActivity(owner, now)
}

func (s *residencyState) observeActivity(owner *session, now time.Time) bool {
	becameIdle := false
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
		busy := busyLane(owner, l)
		if a.busy && !busy && l.serving() {
			becameIdle = true
		}
		a.busy = busy
		if busy {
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
	return becameIdle
}
func busyLane(s *session, l coldLane) bool {
	return s.warm.active[l.ID] > 0 || signalNumber(l.Active) > 0 || signalNumber(l.Backend.Running) > 0 || signalNumber(l.Backend.Waiting) > 0
}
func (s *residencyState) recordUse(id string, now time.Time) {
	if a := s.ages[id]; a != nil {
		s.recordModelActivity(a.model, now)
	}
}

// A request can begin and finish entirely between worker status reports.
// Idle time for every local copy starts no earlier than the last model use.
func (s *residencyState) recordModelActivity(model string, now time.Time) {
	for _, a := range s.ages {
		if a.model == model && now.After(a.lastUse) {
			a.lastUse = now
		}
	}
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

// A newly idle lane may unblock queued placement before the next
// periodic pass. No request arrived, so do not decay demand again.
func (r *Registry) hintIdleCapacity(s *session) {
	if r.planner.mode != "demand" || len(r.warmQueue) == 0 || s.cold != nil || s.residency.mutating() || s.restorePending {
		return
	}
	for model := range r.warmQueue {
		if slices.Contains(s.Capabilities, model) && r.hasWaitingRequest(model, s.Provider) {
			select {
			case s.demandWake <- struct{}{}:
			default:
			}
			return
		}
	}
}

func (r *Registry) residencyLoop(s *session) {
	tick := time.NewTicker(r.planner.cycle)
	defer tick.Stop()
	for {
		hinted := false
		select {
		case <-s.life.Done():
			return
		case <-tick.C:
		case <-s.restoreWake:
		case <-s.demandWake:
			hinted = true
		}
		if !hinted {
			r.reconcileLockedLanes(s)
		}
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
	r.applyDemandHint(now)
	if s.restorePending || !r.canPlan(s) || s.cold != nil || s.residency.mutating() {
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
			s.residency.recordModelActivity(model, now)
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
		// Do not let a deferred expansion hide a different queued model.
		if r.planner.mode == "demand" && !slices.ContainsFunc(r.warmQueue[model], func(w *warmWaiter) bool {
			return w.ctx.Err() == nil && slices.Contains(w.providers, s.Provider) && !r.awaitingAdmissionStatus(model, w) && !r.deferPeerExpansion(s, model, w, now)
		}) {
			continue
		}
		if s.requestPlan(model) != nil {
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
func (l coldLane) idleCandidate() bool {
	return l.State != "stopped" && l.State != "error" && l.State != "cold"
}

func (r *Registry) idleSleep(s *session, now time.Time) *residencyAction {
	if !s.actions["sleep_lane"] || s.lockUpdates["*"].held {
		return nil
	}
	usable := 0
	busy := make(map[string]bool)
	for _, l := range s.residency.rows {
		if l.idleCandidate() {
			usable++
		}
		// A lease can outlive a temporarily missing lane in the status.
		if busyLane(s, l) || s.bookedModels[l.Model] > 0 {
			busy[l.Model] = true
		}
	}
	if usable <= 1 {
		return nil
	}
	for _, l := range s.residency.rows {
		if busy[l.Model] || s.lockUpdates[l.ID].held || !l.idleCandidate() {
			continue
		}
		a := s.residency.ages[l.ID]
		queued, _ := r.waitingOn(s.Provider, l.Model)
		if r.benchmarkHeldLocked(s.Provider, l.Model, l.ID) || a == nil || l.Cold || l.Transition != "" || !l.SleepEnabled || queued > 0 || now.Before(s.residency.retry[l.ID]) {
			continue
		}
		level := 0
		if l.Sleep == "sleeping" && a.level < 2 && !a.sleepSince.IsZero() && now.Sub(a.sleepSince) >= 24*time.Hour {
			level = 2
		} else if (l.State == "loaded" || l.State == "running") && (l.Sleep == "awake" || l.Sleep == "unknown") && now.Sub(a.lastUse) >= r.planner.idle {
			level = 1
		}
		if level == 0 || level == 1 && s.residency.lastFreshCopy(l) {
			continue
		}
		if action := r.idleTransition(s, l, level); action != nil {
			return action
		}
	}
	return nil
}

// Keep one copy free of retained sleep allocations on idle workers.
// Reclaim and an explicit drain can still release its GPU when needed.
func (s *residencyState) lastFreshCopy(l coldLane) bool {
	if !l.beforeFirstSleep() {
		return false
	}
	hasSlept := false
	for _, peer := range s.rows {
		if peer.ID == l.ID || peer.Model != l.Model {
			continue
		}
		if peer.beforeFirstSleep() {
			return false
		}
		if peer.Sleep == "sleeping" || peer.serving() && signalNumber(peer.LastWake) > 0 {
			hasSlept = true
		}
	}
	return hasSlept
}

// Sleeping can relocate weights to host RAM. When measured headroom
// cannot cover that peak, only a removable lane may be unloaded.
func (r *Registry) idleTransition(s *session, l coldLane, level int) *residencyAction {
	a := &residencyAction{model: l.Model, lane: l.ID, command: "sleep_lane", level: level}
	if canSleep(s, l, level) {
		return a
	}
	if l.Static || l.ID == "" || l.Model == "" {
		return nil
	}
	if r.coldApply {
		if !s.actions["apply_lanes"] || r.benchmarkHeldLocked(s.Provider, "", "") {
			return nil
		}
	} else if !s.actions["delete_lane"] {
		return nil
	}
	a.command = "delete_lane"
	return a
}

func canSleep(s *session, l coldLane, level int) bool {
	available, required, known := s.sleepBudget(l, level)
	return !known || available >= required
}

func (s *session) sleepBudget(l coldLane, level int) (float64, float64, bool) {
	available, known := hostAvailableMB(s.Runtime)
	// Sleep cannot share a pending load, even for the same model.
	var reserved coldDevices
	s.excludeRestoreGPUs(&reserved)
	available = max(0, available-s.reservedHostExcept(nil)-reserved.restoreHostMB())
	return available, s.residency.profiles[l.Model].sleepHostMB(level, l), known
}

func (p coldProfile) sleepHostMB(level int, l coldLane) float64 {
	// Without a measured peak, budget the VRAM that can move to the host.
	cost := max(4096, cmp.Or(l.VRAM, p.Loaded, p.Base)-p.Residual)
	transient := p.SleepL1
	if level == 2 {
		transient = p.SleepL2
		cost = 4096
		if p.Disk > 0 {
			cost = float64(p.Disk) / (1 << 20)
		}
	}
	if transient != nil && *transient > 0 {
		cost = *transient
	}
	// The transient is an increase. Only the total sleeping footprint
	// can be reduced by RAM the process tree already holds after a wake.
	return hostMarginMB + max(cost, p.HostResidual-positiveMB(l.Host))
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
