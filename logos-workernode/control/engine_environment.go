package main

import (
	"cmp"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"logos.local/worker/lane"
)

// Calibration and CUDA warmup use the interpreter that owns the installed vLLM runtime.
func vllmPython(ctx context.Context, args ...string) *exec.Cmd {
	if st, err := os.Stat("/opt/venv/bin/python"); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0111 != 0 {
		return exec.CommandContext(ctx, "/opt/venv/bin/python", args...)
	}
	return exec.CommandContext(ctx, "/usr/local/bin/python3", args...)
}

func compilerSetup(c lane.Config, workerSelector string) error {
	cc := strings.Fields(os.Getenv("CC"))
	choices := []string{"cc", "gcc", "clang"}
	if len(cc) > 0 {
		choices = append([]string{cc[0]}, choices...)
	}
	found := false
	for _, s := range choices {
		if _, err := exec.LookPath(s); err == nil {
			found = true
			break
		}
	}
	if !found {
		return errors.New("vLLM/Triton requires a C compiler for kernel compilation")
	}
	if cmp.Or(c.GPUs, workerSelector) == "none" {
		return nil
	}
	if _, err := exec.LookPath("nvcc"); err == nil {
		return nil
	}
	for _, root := range []string{os.Getenv("CUDA_HOME"), "/usr/local/cuda", "/usr/local/cuda-13.2", "/usr/local/cuda-13.1", "/usr/local/cuda-13", "/usr/local/cuda-12.8", "/usr/local/cuda-12"} {
		if root != "" {
			if _, err := exec.LookPath(filepath.Join(root, "bin", "nvcc")); err == nil {
				return nil
			}
		}
	}
	return errors.New("vLLM requires a CUDA compiler for kernel compilation")
}

func (e *laneEngine) waitHeadroom(ctx context.Context, c lane.Config) error {
	e.mu.Lock()
	profile := e.profiles[c.Model]
	needed := lane.Estimate(c, profile)
	count, err := c.GPUCount(e.cfg.Engines.VLLM.Args)
	snap := e.gpu.Snapshot()
	gmu, _ := lane.GMU(c, profile, snap.Total/float64(max(1, len(snap.Devices))))
	e.mu.Unlock()
	if needed <= 0 || count <= 0 || err != nil {
		return nil
	}
	for attempt := 0; attempt < 3; attempt++ {
		if !e.gpu.Poll(ctx) {
			return ctx.Err()
		}
		snap = e.gpu.Snapshot()
		fit := true
		for _, d := range snap.Devices {
			if !shareGPU(c.GPUs, []int{d.Extra.Index}) {
				continue
			}
			if d.Free < max(needed/float64(count)*1.005, gmu*d.Total) {
				fit = false
			}
		}
		if fit || attempt == 2 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// FlashInfer compiles CUDA kernels in a single process before concurrent TP ranks start.
func (e *laneEngine) warmupKernels(ctx context.Context) {
	if s := e.gpu.Snapshot(); !s.NvidiaAvailable || len(s.Devices) == 0 {
		return
	}
	root := cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), e.cfg.Worker.Cache, e.cfg.Worker.Models)
	args := []string{"-m", "logos_worker_node.flashinfer_warmup", "--workspace-base", root}
	for _, m := range e.cfg.Logos.Configured {
		args = append(args, "--model", m)
	}
	cmd := vllmPython(ctx, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		log.Print("FlashInfer warmup failed; vLLM will compile kernels at first launch: ", err)
	}
}
