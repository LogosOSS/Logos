package main

import (
	"os"
	"path/filepath"
	"testing"

	"logos.local/worker/device"
)

// The selector describes the requested placement. The final CUDA environment
// decides where vLLM actually runs and can invalidate that placement.
func TestLaneReportsOnlyKnownGPUOccupancy(t *testing.T) {
	e, l := observedTestLane()
	binary := filepath.Join(t.TempDir(), "nvidia-smi")
	sample := "#!/bin/sh\necho '1,GPU-b,A40,4000,16000,1,35,85,8.6\n0,GPU-a,A40,4000,16000,1,35,85,8.6'\n"
	if err := os.WriteFile(binary, []byte(sample), 0700); err != nil {
		t.Fatal(err)
	}
	e.gpu = device.NewNvidiaAt(binary)
	e.gpu.Poll(t.Context())
	if n := len(e.gpu.Snapshot().Devices); n != 2 {
		t.Fatalf("expected two devices, got %d", n)
	}
	e.cfg.Worker.GPUs = ""
	for _, tc := range []struct {
		selector string
		count    int
		env      map[string]string
		want     string
	}{
		{"1,0", 1, nil, "1"}, {"2,3", 2, nil, "2,3"}, {"0", 1, nil, "0"},
		{"all", 1, nil, "0"}, {"all", 2, nil, "0,1"}, {"all", 3, nil, ""},
		{"", 1, nil, ""}, {"1", 2, nil, ""},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": "1"}, "1"},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": "2,0"}, "2"},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": "GPU-example"}, ""},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": "all"}, ""},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": ""}, ""},
		{"0", 1, map[string]string{"CUDA_VISIBLE_DEVICES": "0,bad"}, ""},
		{"0", 1, map[string]string{"CUDA_DEVICE_ORDER": "FASTEST_FIRST"}, ""},
		{"0", 1, map[string]string{"CUDA_DEVICE_ORDER": ""}, ""},
		{"0", 1, map[string]string{"CUDA_DEVICE_ORDER": "PCI_BUS_ID"}, "0"},
	} {
		l.config.GPUs = tc.selector
		l.config.Engine.TP = tc.count
		l.config.Engine.Env = tc.env
		status := e.laneStatusLocked(l)
		if status["effective_gpu_devices"] != tc.selector || status["occupied_gpu_devices"] != tc.want {
			t.Errorf("selector=%q count=%d env=%v: effective=%q occupied=%q want %q/%q", tc.selector, tc.count, tc.env, status["effective_gpu_devices"], status["occupied_gpu_devices"], tc.selector, tc.want)
		}
	}
	l.config.GPUs = ""
	e.cfg.Worker.GPUs = "1,0"
	l.config.Engine.TP = 2
	l.config.Engine.Args = []string{"--tensor-parallel-size", "1"}
	if got := e.laneStatusLocked(l)["occupied_gpu_devices"]; got != "1" {
		t.Errorf("launch override used %v", got)
	}
}

func TestRecoveringLaneReportsStoppingAndKnownVersion(t *testing.T) {
	e, l := observedTestLane()
	e.version = "1.2.3"
	l.transition = "recovering"
	state := e.laneStatusLocked(l)
	if state["transition"] != "stopping" || state["nightly_vllm_version"] != "1.2.3" || state["nightly_prefix_caching_checked"] != true {
		t.Fatal("inconsistent transition or missing engine version")
	}
}
