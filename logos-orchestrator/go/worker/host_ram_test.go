package worker

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestLoadFootprintUsesWholeLaneMeasurements(t *testing.T) {
	p := coldProfile{TP: 1, Host: 6000, CalibrationsByTP: []hostCalibration{{TP: 1, Host: 4000}, {TP: 2, Host: 12000}}}
	if p.hostFootprint("a", nil, 0, false) != 6000 || p.hostFootprint("a", nil, 2, false) != 12000 {
		t.Fatal("wrong process tree for selected rank count")
	}
	p.OverriddenFields = []string{"host_ram_mb"}
	if p.hostFootprint("a", nil, 2, false) != 6000 {
		t.Fatal("lost explicit override")
	}
	rows := []coldLane{
		{Host: 8500, laneTelemetry: laneTelemetry{Model: "a", State: "running"}},
		{Host: 12000, laneTelemetry: laneTelemetry{Model: "a", Sleep: "sleeping"}},
		{Host: 20000, laneTelemetry: laneTelemetry{Model: "b", State: "running"}},
	}
	if got := p.hostFootprint("a", rows, 2, false); got != 8500 {
		t.Fatal(got)
	}
}

func TestThirdReplicaUsesHostRAMBeforeSleep(t *testing.T) {
	f := simpleFixture()
	devices := f["devices"].(map[string]any)
	devices["devices"] = append(devices["devices"].([]any), map[string]any{
		"memory_total_mb": 24000, "memory_free_mb": 3000, "extra": map[string]int{"index": 2},
	})
	f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + 85000
	profile := f["model_profiles"].(map[string]any)["resident"].(map[string]any)
	profile["host_ram_mb"] = 140000
	profile["tensor_parallel_size"] = 1
	lane := func(id, gpu string, host int, wake any) map[string]any {
		return map[string]any{
			"lane_id": id, "gpu_devices": gpu, "model": "resident", "runtime_state": "loaded", "sleep_state": "awake",
			"host_ram_mb": host, "last_cold_load_s": 30, "last_wake_from_sleep_s": wake,
			"lane_config": map[string]any{"vllm_config": map[string]int{"tensor_parallel_size": 1}},
		}
	}
	f["lanes"] = []any{lane("resumed", "0", 112000, 2), lane("fresh", "2", 42000, nil)}
	r, s, _ := residentRegistry(t, f)
	if reason := r.manualRejection(s, "resident"); reason != "" {
		t.Fatal(reason)
	}
	plan, why := r.reserveManual(s, "resident", 0)
	if plan == nil || plan.params["gpu_devices"] != "1" || plan.hostMB != 42000 || s.pendingHost("other") != 42000 {
		t.Fatal("wrong replica reservation", plan, why)
	}
	if !s.recheckLoad(plan, s.planManualLoad("resident", 0, plan)) {
		t.Fatal("dispatch rejected a fitting replica")
	}
	f["host_memory"].(map[string]any)["available_mb"] = hostMarginMB + 41999
	s.Runtime = coldRuntime(t, f)
	if s.recheckLoad(plan, s.planManualLoad("resident", 0, plan)) || !strings.Contains(r.manualRejection(s, "resident"), "host RAM") {
		t.Fatal("replica spent the safety margin")
	}
	s.releaseLoad(plan)
	f["lanes"] = []any{lane("resumed", "0", 86000, 2), lane("fresh", "2", 110000, 3)}
	f["host_memory"].(map[string]any)["available_mb"] = 20000
	simpleReport(t, s, f, time.Now())
	if !strings.Contains(r.manualRejection(s, "resident"), "host RAM") || manualPlan(s, "resident", 0) != nil || planPlacement(s, "resident", true) != nil {
		t.Fatal("two resumed copies left insufficient RAM for a third")
	}
}

func TestReplicaHostEstimateKeepsLargestComparableReadingAndFloors(t *testing.T) {
	p := coldProfile{TP: 1, Host: 90000, Disk: 100000 << 20}
	first := coldLane{
		laneTelemetry: laneTelemetry{ID: "first", Model: "a", State: "running", Sleep: "awake"},
		Config:        map[string]any{"vllm_config": map[string]any{"tensor_parallel_size": 1}},
		Host:          9000, ColdSeconds: json.RawMessage("20"), LastWake: json.RawMessage("null"),
	}
	second := first
	second.ID, second.Host = "second", 6000
	rows := []coldLane{first, second}
	check := func(want float64) {
		t.Helper()
		if got := p.hostFootprint("a", rows, 0, true); got != want {
			t.Fatalf("replica charge %v, want %v", got, want)
		}
	}
	check(9000)
	p.HostResidentBytes = 10000 << 20
	check(10000)
	p.CalibrationsByTP = []hostCalibration{{TP: 1, Host: 11000}, {TP: 2, Host: 30000}}
	check(11000)
	p.OverriddenFields = []string{"host_ram_mb"}
	check(90000)
	p.Host = 7000
	check(9000)
}

func TestReplicaHostEstimateFallsBackWithoutComparableReading(t *testing.T) {
	p := coldProfile{TP: 1, Host: 90000}
	for name, change := range map[string]func(*coldLane){
		"different model":      func(l *coldLane) { l.Model = "b" },
		"different ranks":      func(l *coldLane) { l.Config = map[string]any{"vllm_config": map[string]any{"tensor_parallel_size": 2}} },
		"missing config":       func(l *coldLane) { l.Config = nil },
		"missing wake history": func(l *coldLane) { l.LastWake = nil },
		"woke":                 func(l *coldLane) { l.LastWake = json.RawMessage("2") },
		"no completed start":   func(l *coldLane) { l.ColdSeconds = nil },
		"starting":             func(l *coldLane) { l.State = "starting" },
		"sleeping":             func(l *coldLane) { l.Sleep = "sleeping" },
		"transition":           func(l *coldLane) { l.Transition = "waking" },
		"no measurement":       func(l *coldLane) { l.Host = 0 },
	} {
		l := coldLane{
			laneTelemetry: laneTelemetry{ID: "first", Model: "a", State: "loaded", Sleep: "awake"},
			Config:        map[string]any{"vllm_config": map[string]any{"tensor_parallel_size": 1}},
			Host:          6000, ColdSeconds: json.RawMessage("20"), LastWake: json.RawMessage("null"),
		}
		change(&l)
		if got := p.hostFootprint("a", []coldLane{l}, 1, false); got != p.Host {
			t.Errorf("%s reduced the estimate to %v", name, got)
		}
	}
}

func TestHostFallbacksForColdAndManualLoads(t *testing.T) {
	f := coldFixture()
	profile := f["model_profiles"].(map[string]any)["org/model"].(map[string]any)
	delete(profile, "host_ram_mb")
	profile["disk_size_bytes"] = 20000 << 20
	f["host_memory"].(map[string]any)["available_mb"] = 10096
	_, s, _ := residentRegistry(t, f)
	if planCold(s, "org/model") != nil || manualPlan(s, "org/model", 0) == nil {
		t.Fatal("disk fallback must only constrain on-demand loads")
	}
	profile["host_resident_bytes"] = 7000 << 20
	r, s, _ := residentRegistry(t, f)
	if manualPlan(s, "org/model", 0) != nil || !strings.Contains(r.manualRejection(s, "org/model"), "host RAM") {
		t.Fatal("missing host shard charge")
	}
	profile["host_ram_mb"] = 6000
	_, s, _ = residentRegistry(t, f)
	if p := planCold(s, "org/model"); p == nil || p.hostMB != 6000 {
		t.Fatal("measurement should replace shard and disk estimates", p)
	}
}

func TestHostHeadroomIsLocalAndExcludesSharedLoads(t *testing.T) {
	f := coldFixture()
	f["host_memory"].(map[string]any)["available_mb"] = 4096 + 2048 + 5999
	r, s, _ := residentRegistry(t, f)
	s.cold = &coldProposal{action: "add_lane", model: "other", hostMB: 6000}
	if _, ok := r.ReadinessFor(7, "org/model"); ok || !strings.Contains(r.manualRejection(s, "org/model"), "host RAM") {
		t.Fatal("spent pending RAM twice")
	}
	if s.pendingHost("other") != 0 {
		t.Fatal("charged a waiter for its own flight")
	}
	r2, _, _ := residentRegistry(t, f)
	if _, ok := r2.ReadinessFor(7, "org/model"); !ok {
		t.Fatal("other provider lost capacity")
	}
	s.cold = nil
	if _, ok := r.ReadinessFor(7, "org/model"); !ok {
		t.Fatal("cached an expired reservation")
	}
}

func TestHostRecheckKeepsOriginalEstimate(t *testing.T) {
	f := coldFixture()
	r, s, _ := residentRegistry(t, f)
	s.cold = s.coldPlan("org/model")
	f["host_memory"].(map[string]any)["available_mb"] = 4096 + 2047
	f["model_profiles"].(map[string]any)["org/model"].(map[string]any)["host_ram_mb"] = 1000
	s.Runtime = coldRuntime(t, f)
	s.statuses++
	if s.coldPlan("org/model") == nil || r.stillNeedsCold(s, s.cold) {
		t.Fatal("dispatched after available RAM dropped below reservation")
	}
	for _, raw := range []string{`{}`, `{"source":"unavailable","available_mb":0}`, `{"source":"proc-meminfo"}`, `{"source":"proc-meminfo","available_mb":null}`} {
		s.Runtime["host_memory"] = json.RawMessage(raw)
		s.statuses++
		if !r.stillNeedsCold(s, s.cold) {
			t.Fatalf("unavailable telemetry blocked load: %s", raw)
		}
	}
}

func TestRestoreUsesRequestedRanksAndRechecksHostCapacity(t *testing.T) {
	f := coldFixture()
	f["model_profiles"].(map[string]any)["org/model"].(map[string]any)["calibrations_by_tp"] = []any{map[string]int{"tp": 2, "host_ram_mb": 12000}}
	f["host_memory"].(map[string]any)["available_mb"] = 16096
	r, s, _ := residentRegistry(t, f)
	job := &restoreWork{command: "add_lane", id: "locked", model: "org/model", config: map[string]any{"gpu_devices": "1,2"}}
	a := &residencyAction{model: job.model, command: job.command}
	if !r.canRestore(s, job, a) || a.hostMB != 12000 {
		t.Fatal("wrong TP charge", a)
	}
	s.residency.action = a
	if s.pendingHost("other") != 12000 {
		t.Fatal("missing restore reservation")
	}
	s.Runtime["host_memory"] = json.RawMessage(`{"source":"proc-meminfo","available_mb":16095}`)
	if r.canRestore(s, job, a) {
		t.Fatal("ignored changed headroom")
	}
	job.config["vllm_config"] = map[string]any{"tensor_parallel_size": 1}
	if job.restoreTP() != 1 {
		t.Fatal("GPU count overrode explicit TP")
	}
}

func TestHostConstraintPreventsEvictionAndReplicaButAllowsWake(t *testing.T) {
	f := residentFixture()
	f["host_memory"].(map[string]any)["available_mb"] = 5000
	f["model_profiles"].(map[string]any)["org/model"].(map[string]any)["host_ram_mb"] = 6000
	r, s, now := residentRegistry(t, f)
	if r.reclaim(s, "org/model", now, false) != nil {
		t.Fatal("evicted for an infeasible load")
	}
	for _, wake := range []bool{false, true} {
		f := simpleFixture()
		f["host_memory"].(map[string]any)["available_mb"] = 5000
		f["lanes"].([]any)[0].(map[string]any)["host_ram_mb"] = 6000
		if wake {
			f["lanes"] = append(f["lanes"].([]any), map[string]any{"lane_id": "parked", "model": "resident", "sleep_state": "sleeping", "runtime_state": "loaded", "gpu_devices": "1"})
		}
		r, s, start := simpleRegistry(t, f)
		simpleReport(t, s, f, start)
		r.chooseSimpleReplica(start)
		now := start.Add(10 * time.Second)
		simpleReport(t, s, f, now)
		p := r.chooseSimpleReplica(now).plan
		if !wake && p != nil || wake && (p == nil || p.action != "wake_lane" || p.hostMB != 0) {
			t.Fatal("unexpected placement", wake, p)
		}
	}
}
