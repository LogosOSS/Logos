package device

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProcessTreeAllocationsAndSharedGPU(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"42/task/42/children": "43", "43/task/43/children": "", "42/smaps_rollup": "Pss: 4096 kB", "43/smaps_rollup": "Pss: 8192 kB", "42/status": "VmRSS: 20480 kB", "43/status": "VmRSS: 18432 kB"} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	p := []ComputeProcess{{"gpu-a", 43, 40}, {"gpu-b", 45, 60}, {"gpu-a", os.Getpid(), 10}}
	v := processMemory(dir, 42, p)
	if v.Host != 12 || v.Source != "pss" || v.VRAM["gpu-a"] != 40 || !v.Occupied["gpu-b"] || v.Occupied["gpu-a"] {
		t.Fatal(v)
	}
	for _, k := range []string{"42/smaps_rollup", "43/smaps_rollup"} {
		if err := os.Remove(filepath.Join(dir, k)); err != nil {
			t.Fatal(err)
		}
	}
	v = processMemory(dir, 42, p)
	if v.Host != 38 || v.Source != "rss" {
		t.Fatal(v)
	}
}

func TestComputeProcessQueryUsesInjectedDriver(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	executable := filepath.Join(dir, "nvidia-smi")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n[ \"$1\" = --query-compute-apps=gpu_uuid,pid,used_memory ] || exit 1\necho 'GPU-1, 421, 256'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if NvidiaPath() == executable {
		t.Fatal("trusted path includes a search-directory binary")
	}
	rows, err := computeProcessesAt(t.Context(), executable)
	if err != nil || len(rows) != 1 || rows[0] != (ComputeProcess{"GPU-1", 421, 256}) {
		t.Fatal(rows, err)
	}
	if _, err := computeProcessesAt(t.Context(), "nvidia-smi"); err == nil {
		t.Fatal("accepted PATH-based binary")
	}
	for _, invalid := range []string{"broken", "GPU-1, 0, 3", "GPU-1, 421, NaN"} {
		if err := os.WriteFile(executable, []byte("#!/bin/sh\necho '"+invalid+"'\n"), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := computeProcessesAt(t.Context(), executable); err == nil {
			t.Fatal(invalid)
		}
	}
}

func TestReleaseChecksRankPIDsButAllowsUnrelatedConsumers(t *testing.T) {
	owned := map[int]bool{100: true, 101: true}
	n := 0
	query := func(context.Context) ([]ComputeProcess, error) {
		n++
		if n == 1 {
			return []ComputeProcess{{"gpu", 101, 500}}, nil
		}
		return []ComputeProcess{{"gpu", 200, 500}}, nil
	}
	if !WaitReleased(t.Context(), owned, time.Millisecond, query) || n != 2 {
		t.Fatal(n)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Millisecond)
	defer cancel()
	if WaitReleased(ctx, owned, time.Millisecond, func(context.Context) ([]ComputeProcess, error) { return []ComputeProcess{{"gpu", 100, 500}}, nil }) {
		t.Fatal("reported a leaked allocation as free")
	}
	if !WaitReleased(t.Context(), owned, time.Millisecond, func(context.Context) ([]ComputeProcess, error) { return nil, os.ErrNotExist }) {
		t.Fatal("missing driver was reported as an observed leak")
	}
}
