package worker

import (
	"encoding/json"
	"testing"
)

func TestColdWakeIgnoresWorkerReportOrder(t *testing.T) {
	data := coldFixture()
	a := map[string]any{"model": "org/model", "lane_id": "a", "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": "1,2"}
	z := map[string]any{"model": "org/model", "lane_id": "z", "runtime_state": "sleeping", "sleep_state": "sleeping", "occupied_gpu_devices": "1,2"}
	for _, rows := range [][]any{{z, a}, {a, z}} {
		data["lanes"] = rows
		s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, data)}}
		if p := planCold(s, "org/model"); p == nil || p.lane != "a" {
			t.Fatalf("expected a deterministic wake of a, got %+v", p)
		}
	}
}

func TestWakeLanePriority(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(a, b *coldLane)
	}{
		{"running before loaded", func(a, b *coldLane) { a.State, b.State = "running", "loaded" }},
		{"loaded before sleeping", func(a, b *coldLane) { a.State, b.State = "loaded", "sleeping" }},
		{"unknown last", func(a, b *coldLane) { a.State, b.State = "sleeping", "unknown" }},
		{"shorter queue", func(a, b *coldLane) { a.Backend.Waiting, b.Backend.Waiting = []byte("2"), []byte("10") }},
		{"lower running", func(a, b *coldLane) { a.Backend.Running, b.Backend.Running = []byte("1"), []byte("5") }},
		{"fewer active", func(a, b *coldLane) { a.Active, b.Active = []byte("1"), []byte("4") }},
		{"lower p95", func(a, b *coldLane) { a.Backend.TTFT, b.Backend.TTFT = []byte(`{"0.5":10}`), []byte(`{"2.5":10}`) }},
		{"more VRAM", func(a, b *coldLane) { a.VRAM, b.VRAM = 4096, 1024 }},
		{"stable ID", func(a, b *coldLane) { a.ID, b.ID = "a", "z" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var a, b coldLane
			a.ID, b.ID = "z", "a"
			tc.set(&a, &b)
			if compareWakeLane(&a, &b) >= 0 || compareWakeLane(&b, &a) <= 0 || compareWakeLane(&a, &a) != 0 {
				t.Fatal("unstable wake order")
			}
		})
	}
}

func TestWakeOnlyOnFittingDevices(t *testing.T) {
	data := coldFixture()
	var devices coldDevices
	if err := json.Unmarshal(coldRuntime(t, data)["devices"], &devices); err != nil {
		t.Fatal(err)
	}
	if plan := devices.wakePlan("m", nil, coldProfile{}, 15000); plan != nil {
		t.Fatal(plan)
	}
	rows := []coldLane{
		{laneTelemetry: laneTelemetry{ID: "a", Model: "m", Sleep: "sleeping"}, GPUs: "0"},
		{laneTelemetry: laneTelemetry{ID: "z", Model: "m", Sleep: "sleeping"}, GPUs: "2"},
	}
	if plan := devices.wakePlan("m", rows, coldProfile{}, 15000); plan == nil || plan.lane != "z" {
		t.Fatal(plan)
	}
	rows[0].Transition = "draining"
	if plan := devices.wakePlan("m", rows, coldProfile{}, 15000); plan != nil {
		t.Fatal("unsafe transition", plan)
	}
}
