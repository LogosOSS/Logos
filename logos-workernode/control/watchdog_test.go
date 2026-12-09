package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchdogRequiresGPUFailuresGraceAndRateLimit(t *testing.T) {
	start := time.Unix(1_000_000_000, 0)
	at := start
	var reboots, logs int
	w := gpuWatchdog{state: t.TempDir(), start: start, now: func() time.Time { return at }, diagnose: func(context.Context, string, map[string]any, int) { logs++ }, reboot: func() error { reboots++; return nil }}
	gpu := map[string]any{"healthy": false, "reason_code": "gpu-error"}
	for range 4 {
		w.tick(t.Context(), gpu)
	}
	if reboots != 0 {
		t.Fatal("rebooted during startup grace")
	}
	at = at.Add(6 * time.Minute)
	w.tick(t.Context(), map[string]any{"healthy": false, "reason_code": "filesystem-eio"})
	w.tick(t.Context(), gpu)
	w.tick(t.Context(), gpu)
	if reboots != 0 {
		t.Fatal("storage failure counted towards GPU threshold")
	}
	w.tick(t.Context(), gpu)
	w.tick(t.Context(), gpu)
	if reboots != 1 || logs != 1 {
		t.Fatal(reboots, logs)
	}
	w.failures = 0
	for range 3 {
		w.tick(t.Context(), gpu)
	}
	if reboots != 1 {
		t.Fatal("rate limit lost")
	}
	at = at.Add(30 * time.Minute)
	w.tick(t.Context(), gpu)
	if reboots != 2 {
		t.Fatal(reboots)
	}
}

func TestStuckRecoveryNotifiesHostOnceAndFallsBackToSentinel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host", "reboot-requested")
	if err := notifyStuckReboot(t.Context(), path, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := notifyStuckReboot(t.Context(), path, func(context.Context) error { return os.ErrPermission }); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != "reboot-requested\n" {
		t.Fatal(string(b), err)
	}
}
func TestLaneReportsConcurrencyFromEngine(t *testing.T) {
	var r recentOutput
	r.Write([]byte("Maximum concurrency for 32,768 tokens"))
	r.Write([]byte(" per request: 8.76x\n"))
	r.Write([]byte("Maximum concurrency for 64 tokens per request: 88x\n"))
	if r.parallel.Load() != 8 {
		t.Fatal(r.parallel.Load())
	}
}

func TestHostRebootRequiresLinuxCUDAAndEveryLaneExhausted(t *testing.T) {
	for _, c := range []struct {
		os, backend string
		allow       bool
	}{{"darwin", "cuda", false}, {"darwin", "", false}, {"linux", "metal", false}, {"linux", "CUDA", true}, {"linux", "", true}} {
		if supportsGPUHostReboot(c.os, c.backend) != c.allow {
			t.Fatal(c)
		}
	}
	stuck := &managedLane{state: "error", stuckVRAM: true}
	for _, l := range []*managedLane{{state: "loaded"}, {state: "error", recoveryAttempts: 4}, {state: "stopped", transition: "recovering", fatal: true}} {
		if exhaustedGPU(map[string]*managedLane{"failed": stuck, "other": l}) {
			t.Fatal("healthy or recoverable sibling did not veto host reboot")
		}
	}
	if !exhaustedGPU(map[string]*managedLane{"failed": stuck, "spent": {state: "error", recoveryAttempts: 5}}) || exhaustedGPU(map[string]*managedLane{"spent": {state: "error", recoveryAttempts: 5}}) {
		t.Fatal("host recovery requires a confirmed stuck allocation")
	}
}
