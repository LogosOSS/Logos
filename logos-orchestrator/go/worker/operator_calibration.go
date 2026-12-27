package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/bits"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

type calibrationProfile struct {
	Source       string            `json:"residency_source"`
	Unsupported  bool              `json:"calibration_unsupported"`
	Reason       string            `json:"calibration_unsupported_reason"`
	Stale        bool              `json:"calibration_stale"`
	NoSleep      bool              `json:"sleep_mode_disabled"`
	Residual     *float64          `json:"sleeping_residual_mb"`
	Transient    *float64          `json:"sleep_l1_transient_host_ram_mb"`
	MinKV        float64           `json:"min_kv_cache_mb"`
	MaxKV        float64           `json:"max_kv_cache_mb"`
	CalibratedKV float64           `json:"calibrated_kv_mb"`
	FixedContext int               `json:"fixed_calibration_context"`
	Pairs        []json.RawMessage `json:"kv_cache_to_max_model_len_pairs"`
	MetalFloor   float64           `json:"metal_capacity_floor_mb"`
}

func (p calibrationProfile) needs(metal bool) bool {
	if p.Unsupported {
		return false
	}
	missingSleep := !metal && !p.NoSleep && (p.Residual == nil || p.Transient == nil)
	if p.Source != "calibrated" || p.Stale || missingSleep || !metal && len(p.Pairs) == 0 {
		return true
	}
	// A single KV point is complete only for a matching fixed calibration.
	if p.MinKV > 0 && p.MinKV == p.MaxKV {
		var point coldKV
		return p.FixedContext <= 0 || p.CalibratedKV != p.MinKV || len(p.Pairs) != 1 ||
			json.Unmarshal(p.Pairs[0], &point) != nil || point.MB != p.MinKV || point.Context != p.FixedContext
	}
	return false
}

type calibrationInfo struct {
	models, needing, skip []string
	profiles              map[string]calibrationProfile
}

func (r *Registry) calibrationInfoLocked(s *session) calibrationInfo {
	var device struct {
		Mode  string  `json:"mode"`
		Total float64 `json:"total_memory_mb"`
	}
	_ = json.Unmarshal(s.Runtime["devices"], &device)
	info := calibrationInfo{models: s.Configured, needing: []string{}, skip: []string{}}
	if len(info.models) == 0 {
		info.models = s.Capabilities
	}
	_ = json.Unmarshal(s.Runtime["model_profiles"], &info.profiles)
	metal := device.Mode == "metal"
	if metal && device.Total > 0 {
		excluded := map[string]bool{}
		for _, node := range r.sessions {
			var profiles map[string]calibrationProfile
			_ = json.Unmarshal(node.Runtime["model_profiles"], &profiles)
			for model, p := range profiles {
				if p.MetalFloor >= device.Total {
					excluded[model] = true
				}
			}
		}
		info.skip = slices.Sorted(maps.Keys(excluded))
	}
	for _, m := range info.models {
		if info.profiles[m].needs(metal) {
			info.needing = append(info.needing, m)
		}
	}
	return info
}
func (i calibrationInfo) whyNot(m string) string {
	p := i.profiles[m]
	switch {
	case !slices.Contains(i.models, m):
		return m + " is not configured on this worker."
	case p.Unsupported:
		if p.Reason != "" {
			return "Calibration is not supported for " + m + ": " + p.Reason
		}
		return "Calibration is not supported for " + m + "."
	case slices.Contains(i.skip, m):
		return m + " needs more memory than this node is known to have, so it cannot be calibrated here."
	case !slices.Contains(i.needing, m):
		return m + " does not need calibration."
	}
	return ""
}
func calibrationParams(skip, models []string) map[string]any {
	lvl, e := strconv.Atoi(strings.TrimSpace(os.Getenv("LOGOS_CALIB_SLEEP_LEVEL")))
	if e != nil {
		lvl = 1
	}
	p := map[string]any{"skip_models": skip, "sleep_level": lvl}
	if len(models) > 0 {
		p["models"] = models
	}
	return p
}

type calibrationInput struct {
	Provider *int64 `json:"provider_id"`
	Model    string `json:"model"`
}

func (o Operations) calibrate(w http.ResponseWriter, q *http.Request, path string) {
	var in calibrationInput
	if o.read(w, q, &in) {
		o.runCalibration(w, q, path, in)
	}
}
func (o Operations) runCalibration(w http.ResponseWriter, q *http.Request, path string, in calibrationInput) {
	start := path != "stop_calibration"
	retry := path == "retry_calibration"
	if in.Provider == nil || retry && strings.TrimSpace(in.Model) == "" {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider ID"})
		return
	}
	if start {
		holds, e := o.Store.LaneHolds(q.Context(), *in.Provider)
		if e != nil {
			opError(w, 503, "Could not read benchmark reservations")
			return
		}
		if len(holds) > 0 {
			writeJSON(w, 409, map[string]string{"detail": "Worker is reserved for nightly benchmarks"})
			return
		}
	}
	r := o.Registry
	r.mu.Lock()
	s, e := r.active(*in.Provider)
	if e != nil {
		r.mu.Unlock()
		opError(w, 503, "Worker not connected")
		return
	}
	if start && reservedEngineLane(s.Runtime) != "" {
		r.mu.Unlock()
		writeJSON(w, 409, map[string]string{"detail": "Calibrate on the worker that owns the engine's GPU."})
		return
	}
	if start && r.benchmarkHeldLocked(s.Provider, "", "") {
		r.mu.Unlock()
		writeJSON(w, 409, map[string]string{"detail": "Worker is reserved for nightly benchmarks"})
		return
	}
	name := s.Worker
	if name == "" {
		name = fmt.Sprint(s.Provider)
	}
	reported := s.HasStatus
	var info calibrationInfo
	if start && reported {
		info = r.calibrationInfoLocked(s)
	}
	r.mu.Unlock()
	var cleared *bool
	answer := func(code int, body map[string]any) {
		if cleared != nil {
			body["verdict_cleared"] = *cleared
		}
		writeJSON(w, code, body)
	}
	var models []string
	var params map[string]any
	action := "stop_calibration_session"
	if start {
		if !reported {
			opError(w, 503, "Worker has not sent its first status yet")
			return
		}
		models = info.needing
		var selected []string
		if in.Model != "" {
			reason := info.whyNot(in.Model)
			if retry && slices.Contains(info.models, in.Model) {
				did, err := o.Store.ClearUnsupported(q.Context(), s.Provider, in.Model)
				if err != nil {
					opError(w, 503, "Profile database unavailable")
					return
				}
				if !did && !info.profiles[in.Model].Unsupported {
					opError(w, 404, in.Model+" is not marked unsupported on this worker")
					return
				}
				cleared = &did
				r.forgetProfileDigest(s.Provider)
				if err = o.deliverRetryProfile(q.Context(), s, in.Model); err != nil {
					answer(503, map[string]any{"error": fmt.Sprintf("The worker did not confirm the cleared verdict (%s). Retry the calibration again.", err)})
					return
				}
				reason = ""
				if slices.Contains(info.skip, in.Model) {
					reason = in.Model + " needs more memory than this node is known to have, so it cannot be calibrated here."
				}
			}
			if reason != "" {
				answer(200, map[string]any{"message": reason, "count": 0, "models": []string{}})
				return
			}
			selected = []string{in.Model}
			models = selected
		}
		if len(models) == 0 {
			writeJSON(w, 200, map[string]any{"message": "No uncalibrated models on this worker", "count": 0, "models": []string{}})
			return
		}
		action, params = "start_calibration_session", calibrationParams(info.skip, selected)
	}
	f, e := o.workerCommand(q.Context(), s, action, params, 30*time.Second)
	if e != nil {
		answer(503, map[string]any{"error": "Worker not connected"})
		return
	}
	if !f.Success {
		answer(409, map[string]any{"error": f.Error})
		return
	}
	if start {
		answer(200, map[string]any{"message": fmt.Sprintf("Calibration session started on %s (%d candidate model(s))", name, len(models)), "models": models, "count": len(models)})
		return
	}
	var out struct {
		Was   bool    `json:"was_active"`
		Model *string `json:"current_model"`
	}
	_ = json.Unmarshal(f.Result, &out)
	msg := "No calibration session was running on " + name
	if out.Was {
		model := "None"
		if out.Model != nil {
			model = *out.Model
		}
		msg = fmt.Sprintf("Calibration session on %s cancelled (was calibrating %s)", name, model)
	}
	writeJSON(w, 200, map[string]any{"message": msg, "was_active": out.Was, "current_model": out.Model})
}

// A revision rejects obsolete worker echoes even when an earlier delivery failed.
func (p Postgres) ClearUnsupported(ctx context.Context, id int64, model string) (bool, error) {
	revision, err := p.ClearUnsupportedRevision(ctx, id, model)
	return revision != nil, err
}
func (o Operations) deliverRetryProfile(ctx context.Context, s *session, model string) error {
	r := o.Registry
	r.mu.Lock()
	supports := s.actions["sync_model_profiles"]
	r.mu.Unlock()
	if !supports {
		return errors.New("the worker does not accept profiles from Logos")
	}
	if r.Profiles == nil {
		return errors.New("profile database unavailable")
	}
	rows, err := r.Profiles.Load(ctx, s.Provider, []string{model})
	if err != nil {
		return err
	}
	f, err := o.workerCommand(ctx, s, "sync_model_profiles", map[string]any{"profiles": rows}, 30*time.Second)
	if err == nil && !f.Success {
		return errors.New(f.Error)
	}
	return err
}

type calibrationWindow struct {
	inside    bool
	attempted map[int64]bool
	owned     map[int64]*session
}

func (r *Registry) CalibratingProviders() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []int64{}
	for id, s := range r.sessions {
		if s.calibrating {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}
func calibrationBusy(s *session) bool {
	var devices coldDevices
	_ = json.Unmarshal(s.Runtime["devices"], &devices)
	size := 0
	if len(devices.Devices) > 0 && devices.Mode == "nvidia" {
		size = 1 << (bits.Len(uint(len(devices.Devices))) - 1)
	}
	for _, l := range s.residency.rows {
		if !busyLane(s, l) {
			continue
		}
		ids, ok := gpuSelector(l.GPUs)
		if size == 0 || !ok || ids == nil || slices.ContainsFunc(ids, func(i int) bool { return i < size }) {
			return true
		}
	}
	return false
}

func (r *Registry) automaticCalibrationEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_CALIB_ENABLED"))) {
	case "false", "0", "no", "off":
		return false
	}
	return r.ColdGuards != nil
}

// Check the same worker capabilities, model profiles and administrative locks
// for admission and dispatch. A draining lane postpones dispatch only.
func (r *Registry) calibrationCandidate(ctx context.Context, id int64) (*session, calibrationInfo, bool, error) {
	r.mu.Lock()
	s, err := r.active(id)
	eligible := err == nil && s.HasStatus && s.warm.healthy && !s.calibrating && !r.cordonedLocked(id) && !r.benchmarkHeldLocked(id, "", "") &&
		reservedEngineLane(s.Runtime) == "" && s.actions["start_calibration_session"] && s.actions["stop_calibration_session"] && s.actions["get_calibration_status"]
	var info calibrationInfo
	var busy bool
	if eligible {
		info = r.calibrationInfoLocked(s)
		eligible = slices.ContainsFunc(info.needing, func(m string) bool { return !slices.Contains(info.skip, m) })
		busy = calibrationBusy(s) || s.residency.mutating() || s.cold != nil
	}
	r.mu.Unlock()
	if !eligible {
		return nil, info, false, nil
	}
	allowed, err := r.ColdGuards.ColdAllowed(ctx, id, "", "*", true)
	if err != nil || !allowed {
		return nil, info, false, err
	}
	return s, info, busy, nil
}

// PendingCalibration checks priority without starting work or consuming an attempt.
func (r *Registry) PendingCalibration(ctx context.Context, inWindow bool) (bool, error) {
	if !inWindow || !r.automaticCalibrationEnabled() {
		return false, nil
	}
	if !r.calibrationTickMu.TryLock() {
		return true, nil
	}
	defer r.calibrationTickMu.Unlock()
	r.mu.Lock()
	ids := slices.Sorted(maps.Keys(r.sessions))
	r.mu.Unlock()
	for _, id := range ids {
		if r.calibrationWindow.inside && r.calibrationWindow.attempted[id] {
			continue
		}
		s, _, _, err := r.calibrationCandidate(ctx, id)
		if err != nil {
			return false, err
		}
		if s != nil {
			return true, nil
		}
	}
	return false, nil
}

// CalibrationTick runs before nightly benchmarks in their shared maintenance
// window. A queued calibration also holds the benchmark slot while a lane drains.
func (r *Registry) CalibrationTick(ctx context.Context, inWindow bool, limit int) (bool, error) {
	if !r.automaticCalibrationEnabled() {
		return false, nil
	}
	r.calibrationTickMu.Lock()
	defer r.calibrationTickMu.Unlock()
	c := &r.calibrationWindow
	if c.owned == nil {
		c.owned = map[int64]*session{}
	}
	if c.inside != inWindow || c.attempted == nil {
		c.attempted = map[int64]bool{}
		c.inside = inWindow
	}
	r.mu.Lock()
	for id, s := range c.owned {
		if r.sessions[id] != s || !s.calibrating {
			delete(c.owned, id)
		}
	}
	ids := slices.Sorted(maps.Keys(r.sessions))
	r.mu.Unlock()
	if r.CalibrationDB != nil {
		claims, err := loadCalibrationClaims(ctx, r.CalibrationDB)
		if err != nil {
			return true, err
		}
		c.owned = map[int64]*session{}
		for _, claim := range claims {
			if claim.Automatic {
				if s, _ := r.sessionCalibration(claim.Provider); s != nil {
					c.owned[claim.Provider] = s
				}
			}
		}
	}
	if !inWindow {
		for id, s := range c.owned {
			call, stop := context.WithTimeout(ctx, 30*time.Second)
			f, e := r.command(call, id, "stop_calibration_session", nil, s)
			stop()
			if e == nil && f.Success {
				delete(c.owned, id)
			}
		}
		return false, nil
	}
	wait := len(c.owned) > 0
	for _, id := range ids {
		if c.attempted[id] {
			continue
		}
		s, info, busy, e := r.calibrationCandidate(ctx, id)
		if e != nil {
			return true, e
		}
		if s == nil {
			continue
		}
		wait = true
		if busy || len(c.owned) >= max(1, limit) {
			continue
		}
		call, stop := context.WithTimeout(ctx, 30*time.Second)
		frame, e := r.calibrationCommand(call, id, "start_calibration_session", calibrationParams(info.skip, nil), s, func() bool {
			return !r.cordonedLocked(id) && !r.benchmarkHeldLocked(id, "", "") && !s.calibrating && s.cold == nil && !s.residency.mutating() && !calibrationBusy(s)
		}, true, limit)
		stop()
		if e == nil && frame.Reason != "maintenance_busy" {
			c.attempted[id] = true
			if frame.Success {
				c.owned[id] = s
			}
		}
	}
	return wait, nil
}
