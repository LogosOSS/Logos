package main

import (
	"os"
	"path/filepath"
	"testing"

	"logos.local/worker/device"
	"logos.local/worker/settings"
)

func TestNightlyBudgetRequiresSelectableNvidiaMemory(t *testing.T) {
	const healthy = "0,GPU-a,A40,4000,16000,1,35,85,8.6"
	const lost = "1,GPU-b,A40,[GPU is lost],[GPU is lost],0,0,0,8.6"
	for _, tc := range []struct {
		selector, inventory string
		want                bool
	}{
		{"all", "", false},
		{"all", lost, false},
		{"all", healthy, true},
		{"1", healthy + "\n" + lost, false},
		{"0", healthy + "\n" + lost, true},
		{"0", "0,GPU-a,A40,4000,16000,[N/A],[N/A],85,8.6", true},
		{"0", "0,GPU-a,A40,0,0,1,35,85,8.6", false},
	} {
		cfg := settings.Defaults()
		cfg.Worker.GPUs = tc.selector
		e := newLaneEngine(cfg)
		binary := filepath.Join(t.TempDir(), "nvidia-smi")
		if tc.inventory != "" {
			if err := os.WriteFile(binary, []byte("#!/bin/sh\necho '"+tc.inventory+"'\n"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		e.gpu = device.NewNvidiaAt(binary)
		e.gpu.Poll(t.Context())
		e.health = device.NewNvidiaAt("").LiveHealth()
		status, err := e.Runtime(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if got := status["supports_nightly_gpu_budget"]; got != tc.want {
			t.Errorf("selector=%s inventory=%q got %v want %v", tc.selector, tc.inventory, got, tc.want)
		}
	}
}
