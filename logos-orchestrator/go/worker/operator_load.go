package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// An empty ID selects the latest attempt for clients that poll by model.
type manualLoadKey struct {
	coldKey
	id string
}

type manualLoad struct {
	id                   string
	status, lane, reason string
	updated              time.Time
	kv                   int64
}

func (m *manualLoad) set(status, lane, reason string) {
	m.status, m.lane, m.reason, m.updated = status, lane, reason, time.Now()
}
func (m *manualLoad) payload(k coldKey) map[string]any {
	result := map[string]any{"status": "unknown", "provider_id": k.provider, "model": k.model, "lane_id": nil, "reason": nil, "updated_at": nil}
	if m == nil {
		return result
	}
	result["load_id"] = m.id
	result["status"], result["updated_at"] = m.status, float64(m.updated.UnixMicro())/1e6
	if m.lane != "" {
		result["lane_id"] = m.lane
	}
	if m.reason != "" {
		result["reason"] = m.reason
	}
	return result
}
func (r *Registry) manualRejection(s *session, model string) string {
	if s != nil && s.deletedModels[model] {
		return "Model is no longer configured on this worker."
	}
	if s != nil && s.calibrating {
		return "Provider is calibrating; its VRAM is reserved for the calibration probes."
	}
	if s != nil && r.benchmarkHeldLocked(s.Provider, model, "") {
		return "The model is reserved for benchmarks."
	}
	if s == nil || !s.HasStatus || !s.warm.healthy || r.cordonedLocked(s.Provider) {
		return "Provider has not reported its lanes yet; try again once it has connected."
	}
	var d coldDevices
	if json.Unmarshal(s.Runtime["devices"], &d) != nil || d.Telemetry != nil && !*d.Telemetry || len(d.Devices) == 0 {
		return "No capacity information for this provider yet; its free VRAM is unknown."
	}
	p := s.residency.profiles[model]
	if p.Source != "calibrated" {
		return fmt.Sprintf("Model '%s' has never been calibrated on this provider; calibrate it before loading.", model)
	}
	required := p.hostFootprint(model, s.residency.rows, p.TP, false)
	if available, ok := hostHeadroom(s.Runtime, s.pendingHost(model)); ok && required > available {
		return fmt.Sprintf("Not enough host RAM to load the model: %.0f MiB required, %.0f MiB available after reservations.", required, available)
	}
	return ""
}
func (o Operations) manual(w http.ResponseWriter, q *http.Request, check bool) {
	var in struct {
		Provider *int64         `json:"provider_id"`
		Model    string         `json:"model"`
		LoadID   string         `json:"load_id"`
		Lane     map[string]any `json:"lane"`
	}
	if !o.read(w, q, &in) {
		return
	}
	if in.Provider == nil || !check && in.Lane == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid load request"})
		return
	}
	model := strings.TrimSpace(in.Model)
	field := "model"
	if !check {
		m, _ := in.Lane["model"].(string)
		model = strings.TrimSpace(m)
		field = "lane.model"
	}
	detail := func(status int, msg string) { writeJSON(w, status, map[string]string{"detail": msg}) }
	if model == "" {
		detail(400, field+" is required")
		return
	}
	r := o.Registry
	if r.coldDisabled || r.ColdGuards == nil {
		detail(503, "Capacity planner not ready")
		return
	}
	k := coldKey{*in.Provider, model}
	r.mu.Lock()
	now := time.Now()
	maps.DeleteFunc(r.manualLoads, func(_ manualLoadKey, m *manualLoad) bool { return now.Sub(m.updated) > 2*time.Hour })
	if check {
		result := r.manualLoads[manualLoadKey{k, in.LoadID}].payload(k)
		r.mu.Unlock()
		writeJSON(w, 200, result)
		return
	}
	s, _ := r.active(k.provider)
	why := r.manualRejection(s, model)
	r.mu.Unlock()
	if why != "" {
		detail(409, why)
		return
	}
	var kv int64
	if v := in.Lane["kv_cache_mib"]; v != nil {
		n, ok := v.(json.Number)
		var e error
		if ok {
			kv, e = n.Int64()
		}
		if !ok || e != nil || kv <= 0 || kv > math.MaxInt64/(1<<20) {
			detail(422, "KV cache must be a positive integer in MiB.")
			return
		}
		cfg, e := o.Store.Config(q.Context(), k.provider)
		if errors.Is(e, sql.ErrNoRows) {
			detail(404, "Worker model configuration is unavailable.")
			return
		}
		if e != nil {
			opError(w, 503, "Provider database unavailable")
			return
		}
		var entries []ConfigEntry
		if json.Unmarshal(cfg.Entries, &entries) != nil {
			opError(w, 503, "Worker model configuration is unavailable.")
			return
		}
		configured := map[string]any{}
		for _, entry := range entries {
			if entry.Model == model {
				maps.Copy(configured, entry.Capability)
				maps.Copy(configured, entry.Overrides)
				break
			}
		}
		if v := configured["kv_cache_memory_bytes"]; v != nil && v != "" {
			detail(409, "This model has a fixed node KV cache. Clear it first.")
			return
		}
		r.mu.Lock()
		selected := manualContext(s, model, kv)
		r.mu.Unlock()
		if selected == 0 {
			detail(422, "Select a calibrated KV cache point for this worker and model.")
			return
		}
		if v := configured["max_model_len"]; v != nil && v != "" && fmt.Sprint(v) != strconv.Itoa(selected) {
			detail(409, "The selected KV point does not match the fixed node context.")
			return
		}
	}
	r.mu.Lock()
	current, _ := r.active(k.provider)
	if current != s {
		r.mu.Unlock()
		detail(409, "Provider has not reported its lanes yet; try again once it has connected.")
		return
	}
	if reason := r.manualRejection(s, model); reason != "" {
		r.mu.Unlock()
		detail(409, reason)
		return
	}
	plan, reason := r.reserveManual(s, model, kv)
	if reason != "" {
		r.mu.Unlock()
		detail(409, reason)
		return
	}
	if r.manualLoads == nil {
		r.manualLoads = map[manualLoadKey]*manualLoad{}
	}
	attempt := &manualLoad{id: randomID(), kv: kv}
	attempt.set("running", "", "")
	accepted := map[string]any{"status": "accepted", "model": model, "provider_id": k.provider, "load_id": attempt.id}
	if plan != nil {
		attempt.lane = plan.lane
		accepted["lane_id"] = plan.lane
	}
	r.manualLoads[manualLoadKey{k, attempt.id}] = attempt
	r.manualLoads[manualLoadKey{coldKey: k}] = attempt
	r.mu.Unlock()
	go o.runManual(s, k, attempt, plan)
	writeJSON(w, 202, accepted)
}
func manualContext(s *session, model string, kv int64) int {
	p := s.residency.profiles[model]
	if p.Engine != "vllm" || p.Source != "calibrated" {
		return 0
	}
	var profiles map[string]calibrationProfile
	_ = json.Unmarshal(s.Runtime["model_profiles"], &profiles)
	if profiles[model].Stale || profiles[model].Unsupported {
		return 0
	}
	floor := p.minimumContext()
	ctx := 0
	for _, point := range p.Pairs {
		if point.MB == float64(kv) && point.Context >= floor {
			ctx = max(ctx, point.Context)
		}
	}
	return ctx
}
func manualPlan(s *session, model string, kv int64) *coldProposal {
	return s.planManualLoad(model, kv, nil)
}

func (s *session) planManualLoad(model string, kv int64, current *coldProposal) *coldProposal {
	// The button adds a fresh copy. Existing awake and sleeping lanes retain
	// their own GPU allocations and configuration.
	var d coldDevices
	if json.Unmarshal(s.Runtime["devices"], &d) != nil || d.Mode != "nvidia" {
		return nil
	}
	p := s.residency.profiles[model]
	mem := p.Base
	if p.Loaded > 0 && (mem <= 0 || p.Loaded < mem) {
		mem = p.Loaded
	}
	if mem <= 0 {
		return nil
	}
	rows, ok := s.manualCapacity(&d, current)
	if !ok {
		return nil
	}
	runtime := s.Runtime
	if kv > 0 {
		ctx := manualContext(s, model, kv)
		if ctx == 0 {
			return nil
		}
		runtime = maps.Clone(runtime)
		var overrides map[string]map[string]any
		_ = json.Unmarshal(runtime["configured_vllm_by_model"], &overrides)
		if overrides == nil {
			overrides = map[string]map[string]any{}
		}
		if overrides[model] == nil {
			overrides[model] = map[string]any{}
		}
		overrides[model]["kv_cache_memory_bytes"] = kv * (1 << 20)
		runtime["configured_vllm_by_model"], _ = json.Marshal(overrides)
		p.Pairs = []coldKV{{MB: float64(kv), Context: ctx}}
	}
	proposal := d.loadPlan(runtime, rows, model, p, mem, loadOptions{})
	if proposal == nil || !hostFits(runtime, proposal.hostMB, d.restoreHostMB()+s.reservedHostExcept(current)) {
		return nil
	}
	if current != nil {
		// Finishing an earlier attempt may free a lower suffix. Keep this
		// reservation's identity until the worker confirms its own lane.
		proposal.lane = current.lane
	}
	return proposal.withFreeID(rows, false)
}
func (o Operations) runManual(s *session, k coldKey, m *manualLoad, plan *coldProposal) {
	r := o.Registry
	ctx, stop := context.WithTimeout(s.life, 30*time.Minute)
	defer stop()
	var err error
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if plan != nil {
			s.releaseLoad(plan)
		}
		if err != nil {
			m.set("failed", m.lane, err.Error())
		} else {
			m.set("succeeded", m.lane, "")
		}
		r.wakeScheduler()
	}()
	for plan == nil {
		r.mu.Lock()
		if r.sessions[s.Provider] != s {
			r.mu.Unlock()
			err = ErrOffline
			return
		}
		if reason := r.manualRejection(s, k.model); reason != "" {
			r.mu.Unlock()
			err = errors.New(reason)
			return
		}
		var reason string
		plan, reason = r.reserveManual(s, k.model, m.kv)
		if reason != "" {
			r.mu.Unlock()
			err = errors.New(reason)
			return
		}
		if plan != nil {
			m.set("running", plan.lane, "")
			r.mu.Unlock()
			break
		}
		changed := r.changeLocked()
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			err = ctx.Err()
			return
		case <-changed:
		}
	}
	holds, e := o.Store.LaneHolds(ctx, s.Provider)
	if e != nil {
		err = e
		return
	}
	action, params := plan.action, plan.params
	if r.coldApply {
		action = "apply_lanes"
		r.mu.Lock()
		rows, ok := s.desiredLaneSet("", params)
		r.mu.Unlock()
		if !ok {
			err = errors.New("worker did not report every resident lane configuration")
			return
		}
		params = map[string]any{"lanes": rows}
	}
	if heldFor(holds, k.model, plan.lane) || len(holds) > 0 && action == "apply_lanes" {
		err = errors.New("The lane is reserved for nightly benchmarks")
		return
	}
	reply, e := r.commandGuarded(ctx, s.Provider, action, params, s, func() bool {
		if action == "apply_lanes" {
			rows, ok := s.desiredLaneSet("", plan.params)
			if !ok || !reflect.DeepEqual(rows, params["lanes"]) {
				return false
			}
		}
		return r.manualRejection(s, k.model) == "" && s.ownsLoad(plan) && s.recheckLoad(plan, s.planManualLoad(k.model, m.kv, plan))
	})
	if e != nil {
		err = e
		return
	}
	if !reply.Success {
		err = errors.New(reply.Error)
		return
	}
	err = r.waitForCold(ctx, s, plan)
}
