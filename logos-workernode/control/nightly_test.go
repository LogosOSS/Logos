package main

import (
	"encoding/json"
	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
	"strings"
	"testing"
)

func TestStrictNightlyAdmissionAndReservationOwnership(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	var c lane.Config
	var err error
	c, err = lane.Decode(map[string]any{"model": "m", "gpu_devices": "0", "vllm_config": map[string]any{"kv_cache_memory_bytes": "1G", "gpu_memory_utilization": 0.5}})
	if err != nil {
		t.Fatal(err)
	}
	devs := device.ParseNvidia("0,GPU-a,A40,4000,16000,1,35,85,8.6")
	o := &budgetObservation{devices: devs, usage: device.ProcessUsage{VRAM: map[string]float64{"GPU-a": 3500}, Occupied: map[string]bool{}}}
	got, err := e.requireBudgetLocked(c, o)
	if err != nil || got[0] != 8512 {
		t.Fatal(got, err)
	}
	if err = e.allowedLocked(c, false); err == nil {
		t.Fatal("normal placement reused a reserved GPU")
	}
	o.usage.Occupied["GPU-a"] = true
	if _, err = e.requireBudgetLocked(c, o); err == nil {
		t.Fatal("foreign process was credited")
	}
	delete(o.usage.Occupied, "GPU-a")
	delete(o.usage.VRAM, "GPU-a")
	if _, err = e.requireBudgetLocked(c, o); err == nil {
		t.Fatal("missing footprint was accepted")
	}
	o.minimum = map[int]float64{0: 8600}
	if got, err = e.requireBudgetLocked(c, o); err != nil || got[0] != 8600 {
		t.Fatal(got, err)
	}
	o.minimum = map[int]float64{0: 13000}
	if _, err = e.requireBudgetLocked(c, o); err == nil || !strings.Contains(err.Error(), "needs") {
		t.Fatal(err)
	}
	o.minimum = map[int]float64{1: 12000}
	if _, err = e.requireBudgetLocked(c, o); err == nil {
		t.Fatal("mismatched restore GPU accepted")
	}
	delete(e.nightly, c.LaneID())
	e.reserved = []int{0}
	if err = e.allowedLocked(c, true); err == nil {
		t.Fatal("nightly overlapped calibration")
	}
}
func TestNightlyRestoreBudgetValidation(t *testing.T) {
	for _, v := range []any{nil, map[string]any{}, map[string]any{"-1": 3300}, map[string]any{"1": "3300"}, map[string]any{"01": 4000, "1": 3300}} {
		if _, err := savedBudget(v); err == nil {
			t.Errorf("%v", v)
		}
	}
	if out, err := savedBudget(map[string]any{"0": json.Number("3299.5")}); err != nil || out[0] != 3299.5 {
		t.Fatal(out, err)
	}
}
