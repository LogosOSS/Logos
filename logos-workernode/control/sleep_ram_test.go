package main

import (
	"context"
	"net/http"
	"testing"
	"testing/synctest"

	"logos.local/worker/device"
	"logos.local/worker/lane"
)

func TestSleepHostRAMBudget(t *testing.T) {
	_, l := observedTestLane()
	l.observation.usage.Host = 5000
	for _, tc := range []struct {
		name    string
		level   int
		profile map[string]any
		want    float64
	}{
		{"relocation", 1, map[string]any{"sleep_l1_transient_host_ram_mb": 2000, "host_ram_residual_mb": 40000}, 35000},
		{"transient", 1, map[string]any{"sleep_l1_transient_host_ram_mb": 45000, "host_ram_residual_mb": 40000}, 45000},
		{"base", 1, map[string]any{"base_residency_mb": 32000, "sleeping_residual_mb": 2000}, 30000},
		{"zero peak", 1, map[string]any{"sleep_l1_transient_host_ram_mb": 0, "loaded_vram_mb": 21000}, 21000},
		{"loaded", 1, map[string]any{"base_residency_mb": 32000, "loaded_vram_mb": 21000}, 21000},
		{"unknown", 1, nil, 4096},
		{"disk", 2, map[string]any{"disk_size_bytes": int64(19000 * mib)}, 19000},
		{"deep sleep", 2, map[string]any{"sleep_l2_transient_host_ram_mb": 2000, "disk_size_bytes": 19000 * mib}, 2000},
	} {
		if got := l.sleepHostMB(tc.level, tc.profile); got != tc.want+4096 {
			t.Errorf("%s: got %.0f MiB, want %.0f MiB", tc.name, got, tc.want+4096)
		}
	}
	l.observation.usage.VRAM = map[string]float64{"one": 12000, "two": 13000}
	if got := l.sleepHostMB(1, map[string]any{"loaded_vram_mb": 21000, "sleeping_residual_mb": 1000}); got != 28096 {
		t.Fatal(got)
	}
}

func TestForcedSleepProtectsPendingStarts(t *testing.T) {
	e, l := observedTestLane()
	e.gpu = device.NewNvidiaAt("")
	e.profiles["m"] = map[string]any{"sleep_l1_transient_host_ram_mb": 30000}
	e.profiles["new"] = map[string]any{"host_ram_mb": 10000}
	e.lanes["new"] = &managedLane{config: lane.Config{Model: "new"}, state: "starting", observation: laneObservation{usage: device.ProcessUsage{Host: 2000}}}
	mem := map[string]any{"source": "proc-meminfo", "available_mb": 42095}
	e.hostMemory = func() map[string]any { return mem }
	var calls int
	mockLaneStatus(t, func(req *http.Request) (int, string, error) {
		calls++
		return 200, "{}", nil
	})
	sleep := func() error {
		_, err := e.Command(t.Context(), "sleep_lane", map[string]any{"lane_id": "m", "mode": "force"})
		return err
	}
	refusal, ok := sleep().(hostPressure)
	if !ok || refusal.ReasonCode() != "host-ram-pressure" || refusal.required != 42096 || calls != 0 || l.transition != "" || l.sleeping != "awake" {
		t.Fatalf("unsafe sleep: %+v, calls=%d, state=%s", refusal, calls, l.sleeping)
	}
	mem["available_mb"] = 42096
	if err := sleep(); err != nil || calls != 1 || l.sleeping != "sleeping" {
		t.Fatal(err, calls, l.sleeping)
	}
	delete(e.lanes, "new")
	mem["available_mb"] = 0
	if _, err := e.sleepWake(t.Context(), "m", true, nil); err != nil || l.sleeping != "awake" {
		t.Fatal("host pressure blocked wake", err)
	}
	mem["source"] = "unavailable"
	if _, ok := sleep().(hostPressure); !ok || calls != 2 || l.sleeping != "awake" {
		t.Fatal("allowed sleep without a current host memory reading")
	}
}

func TestConcurrentSleepsRecheckMemoryAfterOffload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, first := observedTestLane()
		e.gpu = device.NewNvidiaAt("")
		second := &managedLane{config: first.config, state: "loaded", sleeping: "awake"}
		second.config.ID = new("second")
		e.lanes["second"] = second
		available, reads := 12000, 0
		e.hostMemory = func() map[string]any {
			reads++
			return map[string]any{"source": "proc-meminfo", "available_mb": available}
		}
		finish := make(chan struct{})
		mockLaneStatus(t, func(req *http.Request) (int, string, error) {
			<-finish
			return 200, "{}", nil
		})
		sleep := func(id string) <-chan error {
			done := make(chan error, 1)
			go func() { _, err := e.sleepWake(t.Context(), id, false, nil); done <- err }()
			synctest.Wait()
			return done
		}
		a, b := sleep("m"), sleep("second")
		ctx, cancel := context.WithCancel(t.Context())
		start := make(chan error, 1)
		go func() { _, _, err := e.claim(ctx, laneStart{}, false, nil, nil); start <- err }()
		synctest.Wait()
		if reads != 1 || second.transition != "draining" || len(start) != 0 {
			t.Errorf("RAM claimed before offload completed: reads=%d transition=%s", reads, second.transition)
		}
		cancel()
		if err := <-start; err != context.Canceled {
			t.Errorf("start did not wait for sleep: %v", err)
		}
		available = 7800
		close(finish)
		if err := <-a; err != nil {
			t.Fatal(err)
		}
		if _, ok := (<-b).(hostPressure); !ok || reads != 2 || second.sleeping != "awake" {
			t.Fatal("second lane did not see first offload")
		}
	})
}
