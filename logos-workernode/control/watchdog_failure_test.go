package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchdogRetainsRateLimitAfterDeniedRestart(t *testing.T) {
	state := t.TempDir()
	marker := filepath.Join(state, ".gpu_watchdog_last_reboot")
	now := time.Unix(1_700_000_000, 0)
	fail := map[string]any{"healthy": false, "reason_code": "gpu-error"}
	diagnostics, attempts := 0, 0
	newWatchdog := func() *gpuWatchdog {
		return &gpuWatchdog{
			state: state, start: now.Add(-6 * time.Minute), now: func() time.Time { return now },
			diagnose: func(_ context.Context, _ string, _ map[string]any, streak int) {
				if streak != 3 {
					t.Fatalf("unexpected failure count %d", streak)
				}
				diagnostics++
			},
			reboot: func() error {
				attempts++
				guard, err := os.Stat(marker)
				if err != nil || !guard.ModTime().Equal(now) || diagnostics != attempts {
					t.Fatal("restart requested before diagnostics and the rate limit were saved", err)
				}
				return os.ErrPermission
			},
		}
	}
	w := newWatchdog()
	w.tick(t.Context(), fail)
	w.tick(t.Context(), fail)
	w.tick(t.Context(), map[string]any{"healthy": true})
	for range 3 {
		w.tick(t.Context(), fail)
	}
	if attempts != 1 || diagnostics != 1 {
		t.Fatal("expected one denied restart", attempts, diagnostics)
	}

	// The process can restart while the original rate limit is still active.
	now = now.Add(10 * time.Minute)
	w = newWatchdog()
	for range 3 {
		w.tick(t.Context(), fail)
	}
	if attempts != 1 || diagnostics != 1 {
		t.Fatal("restart rate limit did not survive a fresh watchdog", attempts, diagnostics)
	}
}
