package worker

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/identity"
)

// Tracked requests account for the calling key's actual share of a model.
// The agent runner subtracts its own work before deciding whether users need GPU capacity.
type ScheduledRequest struct {
	registry         *Registry
	id               string
	provider, model  int64
	key, priority    int
	arrived, started time.Time
}

func (r *Registry) Track(id string, model, provider int64, key, priority int) *ScheduledRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tracked == nil {
		r.tracked = map[string]*ScheduledRequest{}
	}
	t := &ScheduledRequest{registry: r, id: id, provider: provider, model: model, key: key, priority: priority, arrived: time.Now()}
	r.tracked[id] = t
	return t
}
func (t *ScheduledRequest) Start(provider int64) {
	t.registry.mu.Lock()
	defer t.registry.mu.Unlock()
	t.provider, t.started = provider, time.Now()
}
func (t *ScheduledRequest) Finish() {
	t.registry.mu.Lock()
	defer t.registry.mu.Unlock()
	delete(t.registry.tracked, t.id)
}

type placementRow struct {
	provider  int64
	name      string
	base      *string
	model     *int64
	modelName *string
	reserved  bool
}
type schedulerStore interface {
	placements(context.Context) ([]placementRow, error)
}

func (p Postgres) placements(ctx context.Context) ([]placementRow, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT p.id,p.name,p.base_url,m.id,m.name,
   EXISTS(SELECT FROM maintenance_benchmark b LEFT JOIN jobs j ON j.id=b.job_id WHERE b.provider_id=p.id
     AND coalesce(nullif(j.request_payload->>'model',''),m.name)=m.name)
   OR EXISTS(SELECT FROM nightly_benchmarks n WHERE n.recovery->>'provider_id'=p.id::text
     AND (coalesce(n.recovery->>'model_scoped','false')!='true' OR n.recovery->>'model'=m.name))
   OR EXISTS(SELECT FROM maintenance_calibration c WHERE c.provider_id=p.id)
   FROM providers p LEFT JOIN model_provider mp ON p.id=mp.provider_id LEFT JOIN models m ON mp.model_id=m.id
   WHERE p.provider_type='logosnode' ORDER BY p.id,m.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []placementRow
	for rows.Next() {
		var d placementRow
		if err := rows.Scan(&d.provider, &d.name, &d.base, &d.model, &d.modelName, &d.reserved); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

type SchedulerState struct {
	Registry       *Registry
	Store          schedulerStore
	Secret, Policy string
}

func (h *SchedulerState) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /logosdb/scheduler_state", h.serve)
}
func (h *SchedulerState) serve(w http.ResponseWriter, q *http.Request) {
	if !identity.AuthorizeInternal(w, q, h.Secret, "Scheduler state endpoint disabled") {
		return
	}
	rows, err := h.Store.placements(q.Context())
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "Scheduler not initialized"})
		return
	}
	policy := strings.ToLower(strings.TrimSpace(h.Policy))
	switch policy {
	case "demand", "lru":
	default:
		policy = "simple"
	}
	writeJSON(w, 200, h.Registry.debugState(rows, policy))
}

type providerDebug struct {
	Name    string                   `json:"name"`
	BaseURL *string                  `json:"base_url"`
	Runtime map[string]any           `json:"runtime"`
	Models  map[int64]map[string]any `json:"models"`
}
type ownership struct {
	active, queued map[int]int
}

func totals(by map[int]int) (all, benchmark int) {
	for k, n := range by {
		all += n
		if k < 0 {
			benchmark += n
		}
	}
	return
}
func (r *Registry) debugState(rows []placementRow, policy string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	requests := map[string]any{}
	counts := map[[2]int64]ownership{}
	depth := 0
	for _, req := range r.tracked {
		k := [2]int64{req.provider, req.model}
		owners := counts[k]
		if owners.active == nil {
			owners = ownership{map[int]int{}, map[int]int{}}
			counts[k] = owners
		}
		var age any
		if req.started.IsZero() {
			depth++
			owners.queued[req.key]++
		} else {
			owners.active[req.key]++
			age = now.Sub(req.started).Seconds()
		}
		requests[req.id] = map[string]any{"model_id": req.model, "provider_id": req.provider, "priority": req.priority, "arrival_age_s": now.Sub(req.arrived).Seconds(), "processing_age_s": age}
	}
	providers := map[int64]*providerDebug{}
	var lanes []laneTelemetry
	var s *session
	for _, d := range rows {
		p := providers[d.provider]
		if p == nil {
			s, _ = r.active(d.provider)
			runtime := map[string]any{"online": s != nil, "cordoned": r.cordonedLocked(d.provider), "session_id": nil, "runtime_revision": nil, "observed_at": nil, "last_heartbeat": nil, "capabilities_models": []string{}, "provider_signals": map[string]any{}}
			lanes = nil
			if s != nil {
				runtime["session_id"] = s.ID
				runtime["runtime_revision"] = s.statuses
				runtime["observed_at"] = s.Runtime["timestamp"]
				runtime["last_heartbeat"] = s.Heartbeat
				runtime["capabilities_models"] = s.Capabilities
				_ = json.Unmarshal(s.Runtime["lanes"], &lanes)
			}
			p = &providerDebug{d.name, d.base, runtime, map[int64]map[string]any{}}
			providers[d.provider] = p
		}
		if d.model == nil || d.modelName == nil {
			continue
		}
		reserved := d.reserved || r.benchmarkHeldLocked(d.provider, *d.modelName, "")
		p.Models[*d.model] = r.debugModel(s, lanes, *d.modelName, counts[[2]int64{d.provider, *d.model}], reserved)
	}
	return map[string]any{"queue_total": depth, "residency_policy": policy, "logosnode": map[string]any{"providers": providers, "tracked_requests": requests}}
}
func metric(raw json.RawMessage) *float64 {
	text := strings.Trim(string(raw), "\"")
	n, e := strconv.ParseFloat(text, 64)
	if e != nil || !(n >= 0) || math.IsInf(n, 0) {
		return nil
	}
	return &n
}
func (r *Registry) debugModel(s *session, lanes []laneTelemetry, model string, owners ownership, reserved bool) map[string]any {
	if owners.active == nil {
		owners = ownership{map[int]int{}, map[int]int{}}
	}
	active, benchmarkActive := totals(owners.active)
	depth, benchmarkDepth := totals(owners.queued)
	engines := []map[string]any{}
	liveLanes, parallel, step := 0, 0, 0
	var running, waiting, cacheMax float64
	hasRunning, hasWaiting, hasCache := false, false, false
	for _, lane := range lanes {
		if lane.Model != model {
			continue
		}
		run, wait := metric(lane.Backend.Running), metric(lane.Backend.Waiting)
		engines = append(engines, map[string]any{"lane_id": lane.ID, "runtime_state": lane.State, "requests_running": run, "queue_waiting": wait})
		if run != nil {
			running += *run
			hasRunning = true
		}
		if wait != nil {
			waiting += *wait
			hasWaiting = true
		}
		cache := metric(lane.Backend.Usage)
		if cache == nil {
			cache = metric(lane.Backend.LegacyUsage)
		}
		if cache != nil {
			hasCache = true
			cacheMax = max(cacheMax, *cache)
		}
	}
	loaded := false
	full := false
	if s != nil {
		liveLanes = s.warm.liveLanes[model]
		for _, l := range s.warm.lanes {
			if l.model != model {
				continue
			}
			loaded = true
			parallel += int(l.parallel)
			// A model-wide reservation is reported separately from engine headroom.
			// A pin for another model removes only that particular lane.
			if !reserved && !r.benchmarkAllows(s, model, l.id, nil) {
				continue
			}
			if l.waiting == 0 && s.warm.healthy && !s.calibrating && (s.cold == nil || s.cold.lane != l.id) {
				step += max(0, l.step-s.warm.fresh[l.id])
			}
		}
		remaining := bookingLimit(liveLanes) - s.bookedModels[model]
		full = remaining <= 0
		step = min(step, max(0, remaining))
	}
	signals := map[string]any{}
	if hasRunning {
		signals["requests_running_current"] = running
	}
	if hasWaiting {
		signals["queue_waiting_current"] = waiting
	}
	if hasCache {
		signals["gpu_cache_usage_percent_max"] = cacheMax
	}
	source := "default"
	if liveLanes > 0 {
		source = "runtime"
	}
	admission := map[string]any{"can_admit": step > 0, "batch_limit": step, "reason": nil}
	if step == 0 {
		if full {
			admission["reason"] = "worker_capacity"
		} else if loaded {
			admission["reason"] = "awaiting_signal"
		} else {
			admission["reason"] = "no_ready_lane"
		}
	}
	return map[string]any{"model_name": model, "loaded": loaded, "active": active, "active_by_api_key": owners.active, "queue_depth": depth, "queued_by_api_key": owners.queued, "benchmark_active": benchmarkActive, "benchmark_queue_depth": benchmarkDepth, "benchmark_reserved": reserved, "max_capacity": bookingLimit(liveLanes), "capacity_source": source, "lane_parallel": parallel, "scheduler_signals": signals, "engine_lanes": engines, "admission": admission}
}
