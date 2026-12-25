package worker

import "testing"

func TestPlacementReadsWorkerHostRAMAndParallelMeasurements(t *testing.T) {
	fixture := coldFixture()
	profile := fixture["model_profiles"].(map[string]any)["org/model"].(map[string]any)
	profile["host_ram_mb"] = 80000
	profile["host_resident_bytes"] = 1 << 32
	profile["host_ram_residual_mb"] = 42000
	profile["calibrations_by_tp"] = []map[string]int{{"tp": 2, "host_ram_mb": 73000}}
	profile["overridden_fields"] = []string{"host_ram_mb"}
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, fixture)}}
	p := placementFor(s, "org/model")
	if p == nil {
		t.Fatal("missing calibrated profile")
	}
	got := p.profile
	if got.Host != 80000 || got.HostResidentBytes != 1<<32 || got.HostResidual != 42000 {
		t.Fatal(got)
	}
	if len(got.CalibrationsByTP) != 1 || got.CalibrationsByTP[0].TP != 2 || got.CalibrationsByTP[0].Host != 73000 {
		t.Fatal(got.CalibrationsByTP)
	}
	if len(got.OverriddenFields) != 1 || got.OverriddenFields[0] != "host_ram_mb" {
		t.Fatal(got.OverriddenFields)
	}
}
