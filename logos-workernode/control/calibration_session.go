package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
)

type activeCalibration struct {
	cancel     context.CancelFunc
	done       chan struct{}
	level      int
	only, skip []string
}

func (e *laneEngine) closeCalibration() {
	e.mu.Lock()
	s := e.calSession
	if s != nil {
		s.cancel()
	}
	e.mu.Unlock()
	if s != nil {
		<-s.done
	}
}

func (e *laneEngine) calibrationCommand(ctx context.Context, action string, p map[string]any) (any, bool, error) {
	switch action {
	case "get_calibration_log":
		name := strings.TrimSpace(stringField(p, "model_name"))
		if name == "" {
			return map[string]any{"ok": false, "error": "model_name is required"}, true, nil
		}
		content := calibrationLogTail(name, 10<<20)
		if content == "" {
			return map[string]any{"ok": false, "error": "No calibration log found on this node for this model"}, true, nil
		}
		return map[string]any{"ok": true, "log_text": content}, true, nil
	case "run_compatibility_precheck":
		name := strings.TrimSpace(stringField(p, "model"))
		if name == "" {
			return map[string]any{"ok": false, "error": "'model' is required"}, true, nil
		}
		e.mu.Lock()
		plan := e.planLocked(name)
		e.mu.Unlock()
		out := e.compatibilityPrecheck(ctx, name, plan)
		out["ok"] = true
		return out, true, nil
	case "stop_calibration_session":
		e.mu.Lock()
		s := e.calSession
		var model any
		if e.calibratingModel != "" {
			model = e.calibratingModel
		}
		if s != nil {
			s.cancel()
		}
		e.mu.Unlock()
		if s == nil {
			return map[string]any{"ok": true, "was_active": false}, true, nil
		}
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		select {
		case <-s.done:
		case <-timer.C:
		case <-ctx.Done():
		}
		return map[string]any{"ok": true, "was_active": true, "current_model": model}, true, nil
	case "start_calibration_session":
		level := 1
		if v, ok := p["sleep_level"]; ok {
			var valid bool
			level, valid = nodeInt(v)
			if !valid {
				return nil, true, fmt.Errorf("sleep_level must be an integer")
			}
		}
		health, err := e.health.Read(ctx)
		if err != nil {
			return nil, true, err
		}
		if health["healthy"] == false {
			return map[string]any{"ok": false, "node_unhealthy": true, "reason_code": health["reason_code"], "error": fmt.Sprintf("node is in a degraded state (reason=%v): %v", health["reason_code"], health["reason_detail"])}, true, nil
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		if e.calSession != nil {
			return map[string]any{"ok": false, "error": "calibration session already in progress"}, true, nil
		}
		run, cancel := context.WithCancel(context.WithoutCancel(ctx))
		only, _ := textList(p["models"])
		skip, _ := textList(p["skip_models"])
		s := &activeCalibration{cancel, make(chan struct{}), level, only, skip}
		e.calSession = s
		e.calibrating = true
		e.changedLocked()
		started := float64(time.Now().UnixNano()) / 1e9
		go e.calibrate(run, s, runVLLMProbe)
		return map[string]any{"ok": true, "sleep_level": level, "started_at": started}, true, nil
	}
	return nil, false, nil
}

func calibrationLogTail(model string, limit int64) string {
	f, err := os.Open(modelLog(logDirectory(), model))
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	prefix := ""
	if st.Size() > limit {
		prefix = fmt.Sprintf("... [truncated, %d bytes omitted] ...\n", st.Size()-limit)
		if _, err = f.Seek(-(limit - int64(len(prefix))), io.SeekEnd); err != nil {
			return ""
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return ""
	}
	return prefix + strings.ToValidUTF8(string(data), "")
}

func (e *laneEngine) calibrationEventLocked(event, model, details string) {
	e.events = append(e.events, map[string]any{"event_id": "calib-" + rand.Text(), "timestamp": time.Now().UTC(), "lane_id": "calibration", "model": model, "event": event, "details": details})
	if len(e.events) > 500 {
		e.events = slices.Clone(e.events[len(e.events)-500:])
	}
	e.changedLocked()
}
func (e *laneEngine) calibrationEvent(event, model, details string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calibrationEventLocked(event, model, details)
}

func (e *laneEngine) planLocked(name string) map[string]any {
	for _, entry := range e.cfg.Entries {
		if entry.Name == name {
			return modelPlan(entry, e.cfg.Engines.VLLM.Args)
		}
	}
	return map[string]any{"model": name}
}
func (e *laneEngine) needsProbeLocked(name string, s *activeCalibration) bool {
	if len(s.only) > 0 && !slices.Contains(s.only, name) || slices.Contains(s.skip, name) {
		return false
	}
	p := e.profiles[name]
	if p["calibration_unsupported"] == true {
		if p["calibration_unsupported_reason"] != requiresRemoteCode {
			return false
		}
		args, _ := textList(e.planLocked(name)["extra_args"])
		source, err := e.modelSourceLocked(name, args)
		if err != nil || !source.approved() {
			return false
		}
		p["calibration_unsupported"] = false
		p["calibration_unsupported_reason"] = nil
		e.changedLocked()
	}
	sleep := s.level > 0 && e.central.keys[name].Key["sleep_enabled"] != false && p["sleep_mode_disabled"] != true
	pairs, _ := p["kv_cache_to_max_model_len_pairs"].([]any)
	low, _ := finiteNumber(p["min_kv_cache_mb"])
	high, _ := finiteNumber(p["max_kv_cache_mb"])
	return p["residency_source"] != "calibrated" || p["calibration_stale"] == true || len(pairs) == 0 || low > 0 && low == high || sleep && (p["sleeping_residual_mb"] == nil || p["sleep_l1_transient_host_ram_mb"] == nil)
}
func (e *laneEngine) reserveModel(ctx context.Context, name string) {
	e.mu.Lock()
	key, ok := e.central.keys[name]
	cfg := bridgeConfig{URL: e.cfg.Logos.URL, Key: e.cfg.Logos.Key, AllowInsecureHTTP: e.cfg.Logos.Insecure}
	e.mu.Unlock()
	args := map[string]any{"model_name": name}
	if ok {
		args["calibration_key_hash"] = key.Hash
		args["slice_gpu_count"] = key.GPUCount
	}
	body, _, err := cfg.corePost(ctx, "calibration-reservation", args)
	if err != nil {
		return
	}
	rows, _ := body["profiles"].(map[string]any)
	if rows[name] != nil {
		e.mu.Lock()
		e.syncProfilesLocked(map[string]any{name: rows[name]})
		e.mu.Unlock()
	}
}

func (e *laneEngine) calibrate(ctx context.Context, s *activeCalibration, measure measurePosition) {
	terminal := "calibration_session_finished"
	e.mu.Lock()
	e.refreshKeysLocked()
	plans := map[string]map[string]any{}
	models := []string{}
	p2p := e.cfg.Engines.VLLM.NCCLP2P
	for _, name := range e.cfg.Logos.Configured {
		if !e.needsProbeLocked(name, s) {
			continue
		}
		plan := e.planLocked(name)
		if lane.ModelRustText(plan) && !lane.ModelRustText(e.cfg.Engines.VLLM.Overrides[name]) {
			e.calibrationEventLocked("calibration_model_skipped", name, "Rust selection requires an explicit per-model env_overrides setting")
			continue
		}
		args, ok := textList(plan["extra_args"])
		if !ok && plan["extra_args"] != nil {
			e.calibrationEventLocked("calibration_model_skipped", name, "extra_args must be a list of strings")
			continue
		}
		if _, err := e.modelSourceLocked(name, args); err != nil {
			e.calibrationEventLocked("calibration_model_skipped", name, err.Error())
			continue
		}
		models = append(models, name)
		plans[name] = plan
	}
	e.calibrationEventLocked("calibration_session_started", "", fmt.Sprintf("models=%d sleep_level=%d", len(models), s.level))
	e.mu.Unlock()
	defer func() {
		if ctx.Err() != nil {
			terminal = "calibration_session_cancelled"
		}
		e.mu.Lock()
		e.calibrating = false
		e.calibratingModel = ""
		e.applyPendingNodeStateLocked()
		e.calibrationEventLocked(terminal, "", fmt.Sprintf("sleep_level=%d", s.level))
		e.calSession = nil
		s.cancel()
		close(s.done)
		e.mu.Unlock()
	}()
	if len(models) == 0 {
		return
	}
	required := []int{}
	for _, name := range models {
		p := plans[name]
		env, _ := p["env_overrides"].(map[string]any)
		if order, ok := env["CUDA_DEVICE_ORDER"]; ok && order != "PCI_BUS_ID" {
			terminal = "calibration_session_cancelled"
			log.Printf("Calibration GPU ordering is unconfirmed for %s", name)
			return
		}
		pin := strings.TrimSpace(stringField(p, "gpu_devices"))
		if pin == "" || pin == "all" {
			continue
		}
		for val := range strings.SplitSeq(pin, ",") {
			i, err := strconv.Atoi(strings.TrimSpace(val))
			if err != nil || i < 0 {
				terminal = "calibration_session_cancelled"
				return
			}
			if !slices.Contains(required, i) {
				required = append(required, i)
			}
		}
	}
	reserved, err := e.acquireCalibrationSlice(ctx, required)
	if err != nil {
		log.Print("Calibration GPU reservation: ", err)
		terminal = "calibration_session_cancelled"
		return
	}
	defer e.releaseCalibrationSlice()
	for _, name := range models {
		if ctx.Err() != nil {
			return
		}
		e.reserveModel(ctx, name)
		e.mu.Lock()
		if !e.needsProbeLocked(name, s) {
			e.calibrationEventLocked("calibration_model_skipped", name, "calibrated meanwhile")
			e.mu.Unlock()
			continue
		}
		e.calibratingModel = name
		level := s.level
		if e.central.keys[name].Key["sleep_enabled"] == false {
			level = 0
		}
		if e.profiles[name] == nil {
			e.overlayLocked(name)
		}
		e.profiles[name]["sleep_mode_disabled"] = e.central.keys[name].Key["sleep_enabled"] == false
		e.calibrationEventLocked("calibration_model_selected", name, "")
		e.mu.Unlock()
		plan := maps.Clone(plans[name])
		pin := stringField(plan, "gpu_devices")
		if pin == "" || pin == "all" {
			ids := []string{}
			for _, idx := range reserved {
				ids = append(ids, strconv.Itoa(idx))
			}
			pin = strings.Join(ids, ",")
			plan["gpu_devices"] = pin
		}
		check := e.compatibilityPrecheck(ctx, name, plan)
		if reason := check["unsupported_reason"]; reason != nil {
			e.calibrationEvent("calibration_model_skipped", name, fmt.Sprintf("unsupported reason=%v", reason))
			e.recordProbeLog(name, map[string]any{"success": false, "unsupported_reason": reason, "gpu_devices": pin, "stages": []map[string]any{{"name": "HF Compatibility Precheck", "status": "failure", "reason_kind": "unsupported", "reason_code": reason}}}, false)
			continue
		}
		plan["_detected_model_kind"] = check["model_kind"]
		if check["fit_tp_idle"] != nil {
			plan["_hf_max_tp_ceiling"] = check["fit_tp_idle"]
			plan["_hf_weight_bytes"] = check["weight_bytes"]
		}
		e.calibrationEvent("calibration_model_started", name, fmt.Sprintf("sleep_level=%d", level))
		started := time.Now()
		probe := e.budgetedProbe(measure, check, device.HostMemory, device.Disk)
		r, err := sweepTP(ctx, plan, len(strings.Split(pin, ",")), level, p2p, logDirectory(), probe)
		if ctx.Err() != nil {
			e.calibrationEvent("calibration_model_cancelled", name, "")
			return
		}
		if err != nil {
			e.calibrationEvent("calibration_model_failed", name, "unexpected: "+err.Error())
			continue
		}
		success := r.Result["success"] == true
		e.mu.Lock()
		profile := e.profiles[name]
		if success {
			mergeMeasurement(profile, r.Profile)
			r.Result["host_ram_mb"] = r.Profile["host_ram_mb"]
			key := e.central.keys[name]
			profile["calibration_id"] = nil
			profile["calibration_origin"] = "local"
			profile["calibration_stale"] = false
			profile["calibration_key"] = key.Key
			profile["config_fingerprint"] = key.Fingerprint
			profile["calibration_duration_s"] = math.Round(time.Since(started).Seconds()*10) / 10
			e.overlayLocked(name)
			e.announceLocked()
			e.calibrationEventLocked("calibration_model_completed", name, fmt.Sprintf("base_residency_mb=%v", r.Result["base_residency_mb"]))
		} else {
			if reason := r.Result["unsupported_reason"]; reason != nil {
				profile["calibration_unsupported"] = true
				profile["calibration_unsupported_reason"] = reason
			}
			e.calibrationEventLocked("calibration_model_failed", name, fmt.Sprintf("error=%v", r.Result["error"]))
		}
		e.calibratingModel = ""
		e.mu.Unlock()
		e.recordProbeLog(name, r.Result, !success)
		if success {
			e.prepareMeasuredCheckpoint(ctx, name, plan, r)
		}
		if r.Result["node_unhealthy_reason"] != nil {
			return
		}
	}
}

func (e *laneEngine) recordProbeLog(name string, verdict map[string]any, includeLog bool) {
	d := maps.Clone(verdict)
	delete(d, "capacity_oom")
	delete(d, "retryable_fatal_reason")
	d["backend"] = "cuda"
	d["log_text"] = nil
	if includeLog {
		if tail := calibrationLogTail(name, 512<<10); tail != "" {
			d["log_text"] = tail
		}
	}
	raw, err := json.Marshal(d)
	if err == nil {
		e.calibrationEvent("calibration_probe_log", name, string(raw))
	}
}

// The slice stays reserved until the optional checkpoint conversion exits.
func (e *laneEngine) prepareMeasuredCheckpoint(ctx context.Context, name string, plan map[string]any, r probeMeasurement) {
	tp, ok := nodeInt(r.Result["tensor_parallel_size"])
	if !ok || tp < 2 {
		return
	}
	opts := map[string]any{}
	for k, v := range plan {
		if engineFields[k] {
			opts[k] = v
		}
	}
	opts["tensor_parallel_size"] = tp
	gpu := stringField(r.Result, "gpu_devices")
	if gpu == "" {
		gpu = stringField(plan, "gpu_devices")
	}
	c, err := lane.Decode(map[string]any{"model": name, "gpu_devices": gpu, "vllm_config": opts})
	if err != nil {
		log.Printf("Cannot prepare measured checkpoint %s: %v", name, err)
		return
	}
	if _, err := e.prepareShards(ctx, c, true); err != nil && ctx.Err() == nil {
		log.Printf("Could not prepare measured checkpoint %s: %v", name, err)
	}
}
