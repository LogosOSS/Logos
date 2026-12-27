package main

import (
	"bytes"
	"logos.local/worker/settings"
	"strconv"
)

type sharedCalibration struct {
	model string
	id    int
}

func (e *laneEngine) rejectUnservedLocked(l *managedLane, r *recentOutput) {
	model := l.config.Model
	p := e.profiles[model]
	id, _ := nodeInt(p["calibration_id"])
	key := sharedCalibration{model, id}
	if id <= 0 || p["calibration_origin"] != "shared" || l.calibrationID != id || e.served[model] == id || e.rejected[key] {
		return
	}
	r.mu.Lock()
	tail := bytes.ToLower(r.bytes)
	r.mu.Unlock()
	if bytes.Contains(tail, []byte("busy or unavailable")) || bytes.Contains(tail, []byte("nccl warn cuda failure")) {
		return
	}
	for _, message := range []string{"out of memory", "no available memory for the cache blocks", "can be stored in kv cache", "free memory on device"} {
		if bytes.Contains(tail, []byte(message)) {
			e.rejected[key] = true
			e.addEventLocked(l, "calibration_rejected", strconv.Itoa(id))
			return
		}
	}
}

func averaged(prior any, v float64) float64 {
	if prev, ok := finiteNumber(prior); ok {
		return .3*v + .7*prev
	}
	return v
}

// Runtime readings describe the current lane. Calibration-owned residency and
// tensor-parallel measurements stay tied to the configuration they measured.
func (e *laneEngine) recordProfileLocked(l *managedLane) {
	if l.state != "loaded" {
		return
	}
	sleeping := l.sleeping == "sleeping"
	if !sleeping && len(l.observation.models) == 0 {
		return
	}
	model := l.config.Model
	if id, ok := nodeInt(e.profiles[model]["calibration_id"]); ok && l.calibrationID == id && !sleeping {
		e.served[model] = id
	}
	var vram float64
	for _, v := range l.observation.usage.VRAM {
		vram += v
	}
	if e.profiles[model] == nil {
		e.overlayLocked(model)
	}
	p := e.profiles[model]
	oldTP, knownTP := nodeInt(p["tensor_parallel_size"])
	tp := l.config.Engine.TP
	host := "host_ram_mb"
	if sleeping {
		host = "host_ram_residual_mb"
	}
	if mb := l.observation.usage.Host; mb > number(p[host]) && effectiveOverrides(&e.cfg, model)[host] == nil {
		p[host] = mb
	}
	p["last_measured_epoch"] = float64(l.observation.at.UnixNano()) / 1e9
	if vram <= 0 {
		return
	}
	if knownTP && p["residency_source"] == "calibrated" && tp != oldTP {
		return
	}
	tpChanged := knownTP && oldTP != tp
	p["engine"] = "vllm"
	p["tensor_parallel_size"] = tp
	gmu := l.config.Engine.GMU
	if gmu != nil && *gmu > 0 {
		p["observed_gpu_memory_utilization"] = *gmu
	}
	if sleeping {
		if tpChanged {
			p["sleeping_residual_mb"] = nil
		}
		p["sleeping_residual_mb"] = averaged(p["sleeping_residual_mb"], vram)
		l.profileState = "sleeping"
		return
	}
	if tpChanged {
		p["sleeping_residual_mb"] = nil
		p["loaded_vram_mb"] = nil
	}
	if kv, err := settings.MemoryMB(l.config.Engine.KV); err == nil && kv > 0 {
		p["kv_budget_mb"] = averaged(p["kv_budget_mb"], kv)
	}
	p["loaded_vram_mb"] = averaged(p["loaded_vram_mb"], vram)
	n, _ := nodeInt(p["measurement_count"])
	p["measurement_count"] = n + 1
	if gmu != nil && *gmu > 0 && l.profileState == "" {
		if prior, ok := finiteNumber(p["min_gpu_memory_utilization_to_load"]); !ok || *gmu < prior {
			p["min_gpu_memory_utilization_to_load"] = *gmu
		}
	}
	l.profileState = "loaded"
}
