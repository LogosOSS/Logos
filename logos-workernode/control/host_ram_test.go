package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestLoadBudgetUsesLocalPeakOrSelectedProbe(t *testing.T) {
	const name = "fixture/host"
	e := newLaneEngine(settings.Defaults())
	runs := []any{map[string]any{"tp": 1, "host_ram_mb": 3700.0}, map[string]any{"tp": 2, "host_ram_mb": 5200.4}}
	e.syncProfilesLocked(map[string]any{name: map[string]any{
		"tensor_parallel_size": 1, "calibrations_by_tp": runs, "host_resident_bytes": 9000 * mib,
	}})
	p := e.profiles[name]
	if p["host_ram_mb"] != 3700.0 || e.hostRAMForLoadLocked(name, 0) != 3700 || e.hostRAMForLoadLocked(name, 2) != 5200.4 {
		t.Fatal(p)
	}
	l := &managedLane{config: lane.Config{Model: name}, state: "loaded", observation: laneObservation{
		at: time.Now(), models: []map[string]any{{"name": name}}, usage: device.ProcessUsage{Host: 7000},
	}}
	e.recordProfileLocked(l)
	mergeMeasurement(p, map[string]any{"host_ram_mb": 6200.0})
	if e.hostRAMForLoadLocked(name, 2) != 7000 || runs[1].(map[string]any)["host_ram_mb"] != 5200.4 {
		t.Fatal(p)
	}
	p["calibration_stale"] = true
	mergeMeasurement(p, map[string]any{"host_ram_mb": 4800.0})
	mergeMeasurement(p, map[string]any{"host_ram_mb": nil})
	if p["host_ram_mb"] != 4800.0 {
		t.Fatal(p)
	}
	e.cfg.Profiles = map[string]map[string]any{name: {"host_ram_mb": 4100}}
	e.overlayLocked(name)
	e.recordProfileLocked(l)
	if e.hostRAMForLoadLocked(name, 2) != 4100 || p["host_ram_mb"] != 4100.0 {
		t.Fatal(p)
	}
	e.syncProfilesLocked(map[string]any{"other": map[string]any{
		"tensor_parallel_size": 2, "host_ram_mb": "NaN", "host_resident_bytes": "10485760",
		"calibrations_by_tp": []any{map[string]any{"tp": 2, "host_ram_mb": "Inf"}},
	}})
	if e.hostRAMForLoadLocked("other", 2) != 10 || e.profiles["other"]["host_ram_mb"] != nil || e.hostRAMForLoadLocked("unknown", 1) != 0 {
		t.Fatal(e.profiles)
	}
}

func TestPrecheckSeparatesHostShardsAndClearsObsoleteEstimate(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	e.gpu = simulatedInventory(t)
	meta := map[string]any{"source": "hf", "_cache_schema_version": 4, "fetched_at": time.Now().Unix(), "weight_bytes": 1200 * mib, "host_resident_bytes": 200 * mib}
	e.hfMetadata.rows = map[string]map[string]any{"model": meta}
	check := e.compatibilityPrecheck(t.Context(), "model", nil)
	if check["weight_bytes"] != 1000*mib || check["host_resident_bytes"] != 200*mib || e.hostRAMForLoadLocked("model", 1) != 200 {
		t.Fatal(check, e.profiles)
	}
	delete(meta, "host_resident_bytes")
	e.compatibilityPrecheck(t.Context(), "model", nil)
	if e.hostRAMForLoadLocked("model", 1) != 0 {
		t.Fatal(e.profiles)
	}
}

func TestProbeRecalculatesRAMWithEachPlacementAndDefersOnPressure(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	e.profiles["m"] = map[string]any{"host_ram_mb": 2500.0, "calibrations_by_tp": []any{map[string]any{"tp": 2, "host_ram_mb": 12000}}}
	ctx := t.Context()
	var budgets []float64
	probe := func(ctx context.Context, p map[string]any, level int, p2p bool, dir string) (probeMeasurement, error) {
		budgets = append(budgets, p["_host_ram_mb"].(float64))
		return probeMeasurement{Result: map[string]any{"success": true}, Profile: map[string]any{}}, nil
	}
	mem := map[string]any{"available_mb": 16384}
	memory := func() map[string]any { return mem }
	run := e.budgetedProbe(probe, map[string]any{"host_resident_bytes": 3000 * mib}, memory, nil)
	plan := map[string]any{"model": "m"}
	if _, err := sweepTP(ctx, plan, 2, 1, true, t.TempDir(), run); err != nil || !slices.Equal(budgets, []float64{12000, 2500}) {
		t.Fatal(err, budgets)
	}
	mem["available_mb"] = 8000
	result, err := sweepTP(ctx, plan, 2, 1, true, t.TempDir(), run)
	if err != nil || result.Result["retryable_fatal_reason"] != "host-ram-pressure" || result.Result["unsupported_reason"] != nil || len(budgets) != 2 {
		t.Fatal(result, err, budgets)
	}
	mem["source"] = "unavailable"
	mem["available_mb"] = 0
	if _, err := run(ctx, map[string]any{"model": "fresh", "tensor_parallel_size": 1}, 1, true, ""); err != nil || budgets[2] != 3000 {
		t.Fatal(err, budgets)
	}
}

func TestCacheProtectsPendingReplicaAndProbeFootprints(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	e.ram = &workerRAMCache{}
	e.profiles["m"] = map[string]any{"base_residency_mb": 30000, "host_ram_mb": 10000, "host_ram_residual_mb": 8000}
	c := lane.Config{Model: "m"}
	e.lanes["a"] = &managedLane{config: c, state: "starting"}
	e.lanes["b"] = &managedLane{config: c, state: "starting"}
	e.lanes["live"] = &managedLane{config: c, state: "loaded"}
	check := func(want float64) {
		t.Helper()
		floor := e.liveRAMFloor(512000, nil)
		if floor != 25600+want {
			t.Fatalf("RAM floor %v, want %v", floor, 25600+want)
		}
	}
	check(20000)
	e.lanes["b"].config.Engine.Sleep = true
	check(20000)
	e.lanes["b"].state = "loaded"
	check(18000)
	e.lanes["b"].sleeping = "sleeping"
	check(10000)
	e.lanes["a"].state = "loaded"
	e.lanes["b"].exitCode = new(int)
	check(0)
	e.cfg.Logos.Configured = []string{"m"}
	e.ram.probe, e.ram.probeMB = "m", 18000
	check(18000)
	e.lanes["live"].config.Engine.Sleep = true
	check(26000)
	e.ram.probe = ""
	check(8000)
}

func TestCacheChargesPinnedAndNonSleepingModelsCumulatively(t *testing.T) {
	e := newLaneEngine(settings.Defaults())
	e.ram = &workerRAMCache{entries: map[string]cacheEntry{"active": {size: 8 * mib}}}
	e.calibratingModel = "active"
	candidates := []cacheCandidate{{name: "a", size: 5 * mib}, {name: "b", size: 6 * mib}}
	keep := e.fitRAMLocked(candidates, 16)
	if !keep["active"] || !keep["a"] || keep["b"] {
		t.Fatal(keep)
	}
	if got := e.fitRAMLocked(candidates, 0); !got["active"] || len(got) != 1 {
		t.Fatal(got)
	}
}
