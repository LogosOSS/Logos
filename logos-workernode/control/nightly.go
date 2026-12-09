package main

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

type budgetError string

func (e budgetError) Error() string    { return string(e) }
func (budgetError) ReasonCode() string { return "nightly_gpu_budget" }

type laneMismatch string

func (e laneMismatch) Error() string    { return string(e) }
func (laneMismatch) ReasonCode() string { return "nightly_lane_identity_mismatch" }

type budgetObservation struct {
	devices device.Summary
	usage   device.ProcessUsage
	minimum map[int]float64
}

func (e *laneEngine) observeBudget(ctx context.Context, pid int, minimum map[int]float64) (*budgetObservation, error) {
	if !e.gpu.Poll(ctx) {
		return nil, budgetError("fresh GPU telemetry is unavailable")
	}
	devices := e.gpu.Snapshot()
	rows, err := device.ComputeProcesses(ctx)
	if err != nil {
		return nil, budgetError("GPU compute processes could not be checked")
	}
	return &budgetObservation{devices, device.ProcessMemory(pid, rows), minimum}, nil
}

func savedBudget(raw any) (map[int]float64, error) {
	rows, ok := raw.(map[string]any)
	if !ok || len(rows) == 0 {
		return nil, budgetError("a saved restore budget must identify its GPUs")
	}
	out := map[int]float64{}
	for k, v := range rows {
		if k == "" || strings.Trim(k, "0123456789") != "" {
			return nil, budgetError("invalid GPU index in saved restore budget")
		}
		n, err := strconv.Atoi(k)
		m := number(v)
		if _, dup := out[n]; dup || err != nil || m <= 0 || math.IsNaN(m) || math.IsInf(m, 0) {
			return nil, budgetError("invalid saved GPU memory budget")
		}
		out[n] = m
	}
	return out, nil
}

func launchGPUs(c lane.Config) string {
	if _, ok := c.Engine.Env["CUDA_VISIBLE_DEVICES"]; ok || cmp.Or(c.Engine.Env["CUDA_DEVICE_ORDER"], "PCI_BUS_ID") != "PCI_BUS_ID" {
		return "all"
	}
	return c.GPUs
}

func (e *laneEngine) blockedLocked(id string, nightly bool) []int {
	out := slices.Clone(e.reserved)
	for _, l := range e.lanes {
		if l.stuckVRAM {
			all := []int{}
			for _, d := range e.gpu.Snapshot().Devices {
				all = append(all, d.Extra.Index)
			}
			out = append(out, lane.Indices(l.config.GPUs, all)...)
		}
	}

	for k, sel := range e.nightly {
		if k != id || !nightly {
			out = append(out, sel...)
		}
	}
	return out
}

func (e *laneEngine) allowedLocked(c lane.Config, nightly bool) error {
	if e.rebootRequested {
		return budgetError("worker requested a host reboot for stuck GPU memory")
	}
	id := c.LaneID()
	sel := launchGPUs(c)
	if nightly && (e.calibrating || e.reserved != nil) {
		return budgetError("a calibration session is holding this worker")
	}
	if held, ok := e.nightly[id]; ok {
		gpus := lane.Indices(sel, nil)
		slices.Sort(gpus)
		if !nightly || !slices.Equal(held, gpus) {
			return budgetError("the lane cannot change its reserved GPUs")
		}
	}
	if shareGPU(sel, e.blockedLocked(id, nightly)) {
		return budgetError("these GPUs are reserved")
	}
	return nil
}

func (e *laneEngine) requireBudgetLocked(c lane.Config, o *budgetObservation) (map[int]float64, error) {
	if err := e.allowedLocked(c, true); err != nil {
		return nil, err
	}
	indices := lane.Indices(launchGPUs(c), nil)
	slices.Sort(indices)
	n, err := c.GPUCount(e.cfg.Engines.VLLM.Args)
	local, localErr := c.GPUCount(nil)
	if err != nil || localErr != nil || n != local || len(slices.Compact(slices.Clone(indices))) != n || len(indices) != n {
		return nil, budgetError("no confirmed NVIDIA GPU group or ambiguous parallelism")
	}
	if o.minimum != nil && len(o.minimum) != n {
		return nil, budgetError("restore GPU group mismatch")
	}
	kv, err := settings.MemoryMB(c.Engine.KV)
	if err != nil || kv <= 0 {
		return nil, budgetError("nightly admission requires explicit KV-cache memory")
	}
	for _, arg := range append(slices.Clone(e.cfg.Engines.VLLM.Args), c.Engine.Args...) {
		flag, _, _ := strings.Cut(arg, "=")
		flag = strings.ReplaceAll(flag, "_", "-")
		if slices.Contains([]string{"--config", "--gpu-memory-utilization", "--device-memory-utilization", "--kv-cache-memory-bytes", "--num-gpu-blocks-override"}, flag) {
			return nil, budgetError("vLLM arguments override the GPU budget")
		}
	}
	healthy := map[int]device.Info{}
	var allowed []int
	for _, d := range o.devices.Devices {
		if d.Health != "faulted" && !slices.Contains(o.devices.Faulted, d.Extra.Index) {
			healthy[d.Extra.Index] = d
			allowed = append(allowed, d.Extra.Index)
		}
	}
	allowed = lane.Indices(e.cfg.Worker.GPUs, allowed)
	if selection, _ := e.cfg.Logos.Overrides[c.Model]["gpu_devices"].(string); selection != "" {
		allowed = lane.Indices(selection, allowed)
	}
	profile := e.profiles[c.Model]
	estimate := lane.Estimate(c, profile) / float64(n)
	calibrated := estimate > kv && profile["residency_source"] == "calibrated" && profile["calibration_stale"] != true && int(cmp.Or(number(profile["tensor_parallel_size"]), 1)) == n && n == c.Engine.TP
	gmu, _ := lane.GMU(c, profile, o.devices.Total/float64(max(1, len(o.devices.Devices))))
	out := map[int]float64{}
	for _, i := range indices {
		d, ok := healthy[i]
		if !ok || !slices.Contains(allowed, i) || d.Total <= 0 || d.Free < 0 || d.Free > d.Total || o.usage.Occupied[d.ID] {
			return nil, budgetError(fmt.Sprintf("GPU %d is unavailable, shared or unhealthy", i))
		}
		laneMB := min(o.usage.VRAM[d.ID], d.Total-d.Free)
		minimum, hasMin := o.minimum[i]
		if o.minimum != nil && !hasMin {
			return nil, budgetError("restore GPU group mismatch")
		}
		if !calibrated && laneMB <= kv && minimum <= kv {
			return nil, budgetError("no measured or calibrated VRAM footprint")
		}
		footprint := laneMB
		if calibrated {
			footprint = max(footprint, estimate)
		}
		need := max(max(footprint, gmu*d.Total)+512, minimum)
		if d.Free+laneMB < need {
			return nil, budgetError(fmt.Sprintf("GPU %d has %.0f MiB available and needs %.0f MiB", i, d.Free+laneMB, need))
		}
		out[i] = need
	}
	if e.nightly == nil {
		e.nightly = map[string][]int{}
	}
	e.nightly[c.LaneID()] = indices
	return out, nil
}

func (e *laneEngine) existingBudget(ctx context.Context, id string, desired *lane.Config) (map[int]float64, error) {
	e.mu.Lock()
	l := e.lanes[id]
	if l == nil || l.process == nil || l.exitCode != nil || l.transition != "" {
		e.mu.Unlock()
		return nil, budgetError("the selected lane is unavailable")
	}
	c, pid := l.config, l.process.Process.Pid
	if desired != nil {
		c = *desired
	}
	e.mu.Unlock()
	o, err := e.observeBudget(ctx, pid, nil)
	if err != nil {
		return nil, err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.lanes[id] != l || l.exitCode != nil || l.transition != "" {
		return nil, budgetError("the selected lane changed during observation")
	}
	return e.requireBudgetLocked(c, o)
}
