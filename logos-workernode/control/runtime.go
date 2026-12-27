package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"logos.local/worker/device"
	"logos.local/worker/lane"
	"maps"
	"os"
	"slices"
	"time"
)

func (e *laneEngine) Hello(ctx context.Context) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	static := []string{}
	for id, l := range e.lanes {
		if l.static {
			static = append(static, id)
		}
	}
	slices.Sort(static)
	result := e.keyFieldsLocked()
	result["capabilities_models"] = slices.Clone(e.cfg.Logos.Capabilities)
	result["configured_models"] = slices.Clone(e.cfg.Logos.Configured)
	result["max_lanes"] = e.cfg.Worker.MaxLanes
	result["static_lane_ids"] = static
	result["calibrating"] = e.calibrating
	result["calibrating_model"] = nil
	if e.calibratingModel != "" {
		result["calibrating_model"] = e.calibratingModel
	}
	pending := []string{}
	for model, profile := range e.profiles {
		if profile["calibration_origin"] == "local" && profile["calibration_id"] == nil {
			pending = append(pending, model)
		}
	}
	slices.Sort(pending)
	result["pending_snapshots"] = pending
	result["actions"] = []string{"infer", "infer_stream", "cancel_command", "get_runtime", "get_lanes", "apply_lanes", "add_lane", "delete_lane", "sleep_lane", "wake_lane", "reconfigure_lane", "get_calibration_status", "start_calibration_session", "stop_calibration_session", "get_calibration_log", "run_compatibility_precheck", "sync_model_profiles", "sync_node_config", "sync_node_settings", "validate_node_config"}
	return result
}
func (e *laneEngine) laneStatusLocked(l *managedLane) map[string]any {
	ps := "not_started"
	var pid any
	if l.process != nil {
		ps = "running"
		pid = l.process.Process.Pid
	}
	state, sleep := l.state, l.sleeping
	sample := l.observation
	launch := l.launchControls
	if l.exitCode != nil {
		ps = "stopped"
		if *l.exitCode != 0 {
			ps = "error"
		}
		// A stopped child can remain registered while its GPU ranks drain.
		// Keep ownership and outstanding request counts, but discard live data.
		if state != "error" {
			state = ps
		}
		sample = laneObservation{}
		launch = nil
		if l.config.Engine.Sleep {
			sleep = "unknown"
		}
	}
	if sleep == "sleeping" && state == "loaded" {
		state = "sleeping"
	}
	if l.active > 0 && state == "loaded" {
		state = "running"
	}
	var trans any
	if l.transition != "" {
		trans = l.transition
		if l.transition == "recovering" {
			trans = "stopping"
		}
	}
	config := l.config
	effective := cmp.Or(config.GPUs, e.cfg.Worker.GPUs)
	occupied := config.OccupiedGPUs(effective, e.cfg.Engines.VLLM.Args, e.gpu.Snapshot())
	models := sample.models
	if models == nil {
		models = []map[string]any{}
	}
	metrics := sample.metrics
	if metrics == nil {
		metrics = map[string]any{}
	}
	usage := sample.usage
	var vram float64
	for _, mb := range usage.VRAM {
		vram += mb
	}
	ramSource := cmp.Or(usage.Source, "unknown")
	vramSource := "unknown"
	if vram > 0 {
		vramSource = "pid"
	}
	if !sample.at.IsZero() && len(models) == 0 && state == "loaded" {
		state = "cold"
	}
	var fingerprint, version any
	if ps == "running" && l.engineSignature == engineSignature(e.cfg.Engines.VLLM) {
		fingerprint = l.engineSignature
	}
	if e.version != "" && e.version != "unknown" {
		version = e.version
	}
	parallel := config.Parallel
	if l.logs != nil {
		if announced := l.logs.parallel.Load(); announced > 0 {
			parallel = int(announced)
		}
	}
	base, _ := json.Marshal(config.Engine)
	allMetrics := map[string]any{}
	_ = json.Unmarshal(base, &allMetrics)
	maps.Copy(allMetrics, metrics)
	return map[string]any{
		"lane_id":                        config.LaneID(),
		"lane_uid":                       "vllm:" + config.LaneID(),
		"model":                          config.Model,
		"port":                           l.port,
		"vllm":                           true,
		"is_static":                      l.static,
		"process":                        map[string]any{"state": ps, "pid": pid, "return_code": l.exitCode},
		"runtime_state":                  state,
		"routing_url":                    fmt.Sprintf("http://127.0.0.1:%d", l.port),
		"inference_endpoint":             "/v1/chat/completions",
		"num_parallel":                   parallel,
		"context_length":                 config.Context,
		"flash_attention":                config.Flash,
		"gpu_devices":                    config.GPUs,
		"effective_gpu_devices":          effective,
		"occupied_gpu_devices":           occupied,
		"sleep_mode_enabled":             config.Engine.Sleep,
		"sleep_state":                    sleep,
		"transition":                     trans,
		"active_requests":                l.active,
		"loaded_models":                  models,
		"lane_config":                    config,
		"nightly_engine_fingerprint":     fingerprint,
		"nightly_vllm_version":           version,
		"nightly_prefix_caching_checked": version != nil,
		"nightly_blocked_vllm_fields":    l.blockedFields,
		"launch_settings":                launch,
		"backend_metrics":                allMetrics,
		"reported_vram_mb":               0,
		"pid_vram_mb":                    vram,
		"device_vram_mb":                 0,
		"effective_vram_mb":              vram,
		"vram_source":                    vramSource,
		"host_ram_mb":                    usage.Host,
		"host_ram_source":                ramSource,
		"last_cold_load_s":               l.coldSeconds,
		"last_wake_from_sleep_s":         l.wakeSeconds,
	}
}
func (e *laneEngine) lanesLocked() []map[string]any {
	out := make([]map[string]any, 0, len(e.order))
	for _, id := range e.order {
		if l := e.lanes[id]; l != nil {
			out = append(out, e.laneStatusLocked(l))
		}
	}
	return out
}
func (e *laneEngine) Runtime(ctx context.Context) (map[string]any, error) {
	// Only a sample started after a lifecycle command can confirm its result.
	e.mu.Lock()
	revision := e.revision
	e.mu.Unlock()
	reading := e.health.Start(ctx)
	e.refreshLanes(ctx)
	health, err := reading.Wait(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	mem := device.HostMemory()
	snap := e.gpu.Snapshot()
	e.mu.Lock()
	defer e.mu.Unlock()
	lanes := e.lanesLocked()
	counts := map[string]int{}
	active := 0
	var vram float64
	transfers := []map[string]any{}
	for _, l := range lanes {
		state := stringField(l, "runtime_state")
		counts[state]++
		vram += number(l["effective_vram_mb"])
		active += l["active_requests"].(int)
		operation := ""
		if state == "starting" {
			operation = "loading"
		} else if l["transition"] == "stopping" {
			operation = "unloading"
		}
		if operation != "" {
			transfers = append(transfers, map[string]any{"lane_id": l["lane_id"], "model": l["model"], "operation": operation, "resident_vram_mb": nil, "reference_vram_mb": nil})
		}
	}
	gpuPool := []int{}
	for _, d := range snap.Devices {
		if d.Health == "ok" {
			gpuPool = append(gpuPool, d.Extra.Index)
		}
	}
	gpuPool = lane.Indices(e.cfg.Worker.GPUs, gpuPool)
	pools := map[string][]int{}
	configured := map[string]map[string]any{}
	gmus := map[string]map[string]any{}
	for _, model := range e.cfg.Logos.Configured {
		var override = map[string]any{}
		maps.Copy(override, e.cfg.Logos.Overrides[model])
		maps.Copy(override, e.cfg.Engines.VLLM.Overrides[model])
		pub := map[string]any{}
		for _, k := range []string{"gpu_memory_utilization", "tensor_parallel_size", "kv_cache_memory_bytes"} {
			if override[k] != nil {
				pub[k] = override[k]
			}
		}
		// Capabilities alone do not pin the window. Decode the engine
		// override exactly as at launch, including quoted numeric values.
		if window := e.cfg.Engines.VLLM.Overrides[model]["max_model_len"]; window != nil {
			pub["max_model_len"] = window
		}
		c, err := lane.Decode(map[string]any{"model": model, "vllm_config": pub})
		if c.Engine.MaxLen > 0 {
			pub["max_model_len"] = c.Engine.MaxLen
		} else {
			delete(pub, "max_model_len")
		}
		if lane.ModelRustText(e.cfg.Engines.VLLM.Overrides[model]) {
			pub["rust_text_only"] = true
		}
		if len(pub) > 0 {
			configured[model] = pub
		}
		if err == nil {
			g, source := lane.GMU(c, e.profiles[model], snap.Total/float64(max(1, len(snap.Devices))))
			gmus[model] = map[string]any{"gpu_memory_utilization": g, "source": source}
		}
		selection, _ := e.cfg.Logos.Overrides[model]["gpu_devices"].(string)
		pools[model] = lane.Indices(selection, gpuPool)
	}
	sha := e.checksum
	if sha == "" {
		sha = "unknown"
	}
	return map[string]any{
		"worker_name":                 e.cfg.Worker.Name,
		"worker_id":                   "",
		"service_version":             "3.0",
		"timestamp":                   now,
		"process_started_at":          e.started,
		"version_checksum":            sha,
		"lifecycle_revision":          revision,
		"transport":                   map[string]any{"connected": false, "worker_id": "", "consecutive_failures": 0},
		"devices":                     snap,
		"gpu_devices":                 e.cfg.Worker.GPUs,
		"host_memory":                 mem,
		"disk":                        device.Disk(cmp.Or(os.Getenv("HF_HOME"), e.cfg.Worker.Models)),
		"capacity":                    map[string]any{"lane_count": len(lanes), "active_requests": active, "loaded_lane_count": counts["loaded"], "sleeping_lane_count": counts["sleeping"], "cold_lane_count": counts["cold"], "total_effective_vram_mb": vram, "free_memory_mb": snap.Free},
		"lanes":                       lanes,
		"lane_transfers":              transfers,
		"model_profiles":              e.runtimeProfilesLocked(),
		"max_lanes":                   e.cfg.Worker.MaxLanes,
		"gpu_performance_score":       e.cfg.Worker.Performance,
		"sleep_mode_disabled":         e.cfg.Engines.VLLM.DisableSleep,
		"node_health":                 health,
		"restore_gpu_pool_by_model":   pools,
		"configured_vllm_by_model":    configured,
		"startup_gmu_by_model":        gmus,
		"supports_benchmark_restart":  true,
		"supports_nightly_gpu_budget": supportsNightlyBudget(e.cfg.Worker.GPUs, snap),
	}, nil
}

// Nightly admission needs a selectable NVIDIA device with measured memory.
// Missing optional sensors do not invalidate a usable memory reading.
func supportsNightlyBudget(selector string, snap device.Summary) bool {
	if !snap.NvidiaAvailable {
		return false
	}
	usable := make([]int, 0, len(snap.Devices))
	for _, d := range snap.Devices {
		if d.Kind == "nvidia" && d.Health != "faulted" && d.Total > 0 && !slices.Contains(snap.Faulted, d.Extra.Index) {
			usable = append(usable, d.Extra.Index)
		}
	}
	return len(lane.Indices(selector, usable)) > 0
}
