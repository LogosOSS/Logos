package worker

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestImmediateLeaseCapturesModelBookingsAndFreeMemory(t *testing.T) {
	r := peerFixture(t, "simple")
	s := r.sessions[1]
	s.Runtime["lanes"] = json.RawMessage(`[
		{"lane_id":"a","model":"m","runtime_state":"loaded","num_parallel":4,"active_requests":2},
		{"lane_id":"b","model":"m","runtime_state":"loaded","num_parallel":4,"active_requests":2}
	]`)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	book := func(id int64) *WarmLease {
		t.Helper()
		l, err := r.AcquireWarm(ctx, []int64{id}, "m", 1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(l.Release)
		return l
	}
	s.Runtime["devices"] = json.RawMessage(`{"telemetry_available":true,"free_memory_mb":1024.75}`)
	s.warm.observe(s.Runtime)
	first := book(1)
	book(2)
	second := book(1)
	s.Runtime["devices"] = json.RawMessage(`{"telemetry_available":true,"free_memory_mb":0}`)
	s.warm.observe(s.Runtime)
	first.Release()
	second.Release()
	third := book(1)
	for _, tc := range []struct {
		lease  *WarmLease
		active float64
		free   int32
	}{{first, 1, 1024}, {second, 2, 1024}, {third, 1, 0}} {
		if got := tc.lease.UtilizationAtArrival; got == nil || *got != tc.active {
			t.Errorf("expected %.0f bookings including the new request", tc.active)
		}
		if got := tc.lease.AvailableVRAMMB(8192); got == nil || *got != tc.free {
			t.Errorf("expected %d MiB free at dispatch", tc.free)
		}
	}
}

func TestLeaseAvailableVRAMMB(t *testing.T) {
	// The last observation per resident model counts. Fractional MiB add up
	// before truncation, and a configured lane alone consumes no memory.
	lanes := json.RawMessage(`[
		{"lane_id":"a","model":"m","runtime_state":"loaded","effective_vram_mb":100,"loaded_models":[{"name":"m"}]},
		{"lane_id":"b","model":"m","effective_vram_mb":512.75,"loaded_models":[{}]},
		{"lane_id":"c","model":"alias","effective_vram_mb":511.5,"loaded_models":[{"name":"other"}]},
		{"lane_id":"d","model":"unused","effective_vram_mb":8192},
		{"lane_id":"e","effective_vram_mb":2048,"loaded_models":[{}]}
	]`)
	for _, tc := range []struct {
		name, devices string
		configured    int64
		want          int32
	}{
		{"no report", "", 2048, 1024},
		{"no telemetry", `{"free_memory_mb":7,"total_memory_mb":8192}`, 2048, 1024},
		{"unavailable sensor", `{"telemetry_available":false,"free_memory_mb":"unknown"}`, 2048, 1024},
		{"exhausted", "", 500, 0},
		{"unconfigured", "", 0, 0},
		{"legacy Nvidia", `{"telemetry_available":false,"nvidia_smi_available":true,"free_memory_mb":3072}`, 2048, 3072},
		{"missing reading", `{"telemetry_available":true}`, 2048, 0},
		{"null reading", `{"telemetry_available":true,"free_memory_mb":null}`, 2048, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := peerFixture(t, "simple")
			s := r.sessions[1]
			s.warm.observe(map[string]json.RawMessage{"lanes": lanes, "devices": json.RawMessage(tc.devices)})
			l := r.acquireWarmLocked([]int64{1}, "m", 1, 0, nil)
			if l == nil {
				t.Fatal("no lease")
			}
			defer l.Release()
			if got := l.AvailableVRAMMB(tc.configured); got == nil || *got != tc.want {
				t.Fatalf("expected %d MiB available", tc.want)
			}
		})
	}
}

func TestInvalidVRAMDoesNotPreventAdmission(t *testing.T) {
	r := peerFixture(t, "simple")
	s := r.sessions[1]
	for _, tc := range []struct {
		devices, footprint string
		configured         int64
	}{
		{`{"telemetry_available":true,"free_memory_mb":"unknown"}`, "0", 8192},
		{`{"telemetry_available":true,"free_memory_mb":2147483648}`, "0", 8192},
		{"{}", `"unknown"`, 8192},
		{"{}", "-1", 8192},
		{"{}", "0", 1 << 31},
	} {
		s.Runtime["devices"] = json.RawMessage(tc.devices)
		s.Runtime["lanes"] = json.RawMessage(`[{"lane_id":"a","model":"m","runtime_state":"loaded","loaded_models":[{}],"effective_vram_mb":` + tc.footprint + `}]`)
		s.warm.observe(s.Runtime)
		l := r.acquireWarmLocked([]int64{1}, "m", 1, 0, nil)
		if l == nil {
			t.Fatalf("invalid memory reading prevented dispatch: %+v", tc)
		}
		l.Release()
		if got := l.AvailableVRAMMB(tc.configured); got != nil {
			t.Errorf("recorded invalid reading %+v as %d MiB", tc, *got)
		}
	}
}
