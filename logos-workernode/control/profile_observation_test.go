package main

import (
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestObservedProfileKeepsCalibrationAndRanksLocalMemory(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	config, err := lane.Decode(map[string]any{"model": "m", "vllm_config": map[string]any{"gpu_memory_utilization": 0.5, "kv_cache_memory_bytes": "1G"}})
	if err != nil {
		t.Fatal(err)
	}
	l := &managedLane{config: config, state: "loaded", calibrationID: 11, observation: laneObservation{at: time.Now(), models: []map[string]any{{"name": "m"}}, usage: device.ProcessUsage{Host: 260, VRAM: map[string]float64{"a": 120, "b": 80}}}}
	p := map[string]any{"calibration_id": 11, "calibration_origin": "shared", "residency_source": "calibrated", "tensor_parallel_size": 2, "base_residency_mb": 321.0}
	e.profiles["m"] = p
	e.recordProfileLocked(l)
	if p["loaded_vram_mb"] != nil || p["host_ram_mb"] != 260.0 || e.served["m"] != 11 {
		t.Fatal(p)
	}
	l.config.Engine.TP = 2
	e.recordProfileLocked(l)
	if p["measurement_count"] != 1 || p["loaded_vram_mb"] != 200.0 || p["kv_budget_mb"] != 1024.0 || p["base_residency_mb"] != 321.0 || p["min_gpu_memory_utilization_to_load"] != 0.5 {
		t.Fatal(p)
	}
	l.sleeping = "sleeping"
	l.observation.usage.Host = 90
	l.observation.usage.VRAM = map[string]float64{"a": 30}
	e.recordProfileLocked(l)
	if p["sleeping_residual_mb"] != 30.0 || p["host_ram_residual_mb"] != 90.0 || p["measurement_count"] != 1 {
		t.Fatal(p)
	}
}
func TestOnlyRejectUnservedSharedCalibrationOnMemoryFailure(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	l := &managedLane{config: lane.Config{Model: "m"}, calibrationID: 41}
	p := map[string]any{"calibration_origin": "shared", "calibration_id": 41}
	e.profiles["m"] = p
	for _, txt := range []string{"port unavailable", "out of memory: all devices are busy or unavailable"} {
		var r recentOutput
		r.Write([]byte(txt))
		e.rejectUnservedLocked(l, &r)
	}
	var r recentOutput
	r.Write([]byte("CUDA: out of memory"))
	e.served["m"] = 41
	e.rejectUnservedLocked(l, &r)
	delete(e.served, "m")
	p["calibration_id"] = 42
	e.rejectUnservedLocked(l, &r)
	if len(e.events) != 0 {
		t.Fatal(e.events)
	}
	p["calibration_id"] = 41
	e.rejectUnservedLocked(l, &r)
	e.rejectUnservedLocked(l, &r)
	if len(e.events) != 1 || e.events[0]["event"] != "calibration_rejected" || e.events[0]["details"] != "41" {
		t.Fatal(e.events)
	}
}
