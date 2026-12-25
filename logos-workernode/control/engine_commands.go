package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"logos.local/worker/lane"
	"maps"
	"math/bits"
	"slices"
	"strings"
	"time"
)

func shareGPU(selector string, required []int) bool {
	if selector == "none" || len(required) == 0 {
		return false
	}
	if selector == "" || selector == "all" {
		return true
	}
	for _, idx := range lane.Indices(selector, nil) {
		if slices.Contains(required, idx) {
			return true
		}
	}
	return false
}

// Prefer unused GPUs, then idle residents that can be drained. A launch
// on unrelated devices can finish while calibration runs.
func (e *laneEngine) calibrationGPUsLocked(selected, required []int) []int {
	var busy, changing []int
	for _, l := range e.lanes {
		devices := lane.Indices(launchGPUs(l.config), selected)
		busy = append(busy, devices...)
		if l.transition != "" || l.state == "starting" || l.stuckVRAM {
			changing = append(changing, devices...)
		}
	}
	for _, i := range required {
		if slices.Contains(changing, i) {
			return nil
		}
	}
	var free, occupied []int
	for _, i := range selected {
		if slices.Contains(changing, i) || slices.Contains(required, i) {
			continue
		}
		if slices.Contains(busy, i) {
			occupied = append(occupied, i)
		} else {
			free = append(free, i)
		}
	}
	size := 1 << (bits.Len(uint(len(selected))) - 1)
	subset := append(slices.Clone(required), free...)
	subset = append(subset, occupied...)
	if len(subset) < size {
		return nil
	}
	subset = subset[:max(size, len(required))]
	slices.Sort(subset)
	return subset
}

func (e *laneEngine) acquireCalibrationSlice(ctx context.Context, required []int) ([]int, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.rebootRequested || e.reserved != nil || len(e.nightly) > 0 {
		e.mu.Unlock()
		return nil, errors.New("GPUs are already reserved")
	}
	snap := e.gpu.Snapshot()
	var all []int
	for _, d := range snap.Devices {
		if d.Health != "faulted" {
			all = append(all, d.Extra.Index)
		}
	}
	slices.Sort(all)
	selected := lane.Indices(e.cfg.Worker.GPUs, all)
	if len(selected) == 0 || len(snap.Devices) == 0 || !snap.TelemetryAvailable {
		e.mu.Unlock()
		return nil, errors.New("GPU inventory unavailable for calibration")
	}
	for _, i := range required {
		if !slices.Contains(selected, i) {
			e.mu.Unlock()
			return nil, fmt.Errorf("calibration GPU %d not available", i)
		}
	}
	subset := e.calibrationGPUsLocked(selected, required)
	if subset == nil {
		e.mu.Unlock()
		return nil, errors.New("a lane operation still holds a required calibration GPU")
	}
	e.reserved = slices.Clone(subset)
	var affected []*managedLane
	for _, l := range e.lanes {
		if shareGPU(launchGPUs(l.config), subset) {
			l.transition = "stopping"
			affected = append(affected, l)
		}
	}
	e.changedLocked()
	e.mu.Unlock()
	for _, l := range affected {
		err := e.waitIdle(ctx, l, 2*time.Minute)
		if err == nil {
			err = e.stop(l)
		}
		if err != nil {
			e.mu.Lock()
			for _, pending := range affected {
				if e.lanes[pending.config.LaneID()] == pending {
					pending.transition = ""
				}
			}
			e.reserved = nil
			e.changedLocked()
			e.mu.Unlock()
			return nil, err
		}
		e.mu.Lock()
		e.addEventLocked(l, "removed", "released GPUs for calibration")
		e.removeLocked(l)
		e.mu.Unlock()
	}
	return subset, nil
}
func (e *laneEngine) releaseCalibrationSlice() {
	e.mu.Lock()
	e.reserved = nil
	e.changedLocked()
	e.mu.Unlock()
}

func needsRestart(a, b lane.Config) bool {
	av, bv := a.Engine, b.Engine
	return a.Model != b.Model || a.GPUs != b.GPUs || av.TP != bv.TP || av.MaxLen != bv.MaxLen || av.MaxSeqs != bv.MaxSeqs || av.Dtype != bv.Dtype || av.Quant != bv.Quant || av.KVType != bv.KVType || av.Eager != bv.Eager || av.Attention != bv.Attention || av.NoReduce != bv.NoReduce || av.Offload != bv.Offload || av.AutoTools != bv.AutoTools || av.ToolParser != bv.ToolParser || av.ReasoningParser != bv.ReasoningParser || !slices.Equal(av.Args, bv.Args)
}

// A planner may omit a static lane. Explicit updates still apply to it,
// without making its devices available to automatic placement.
func (e *laneEngine) snapshotApply(next map[string]lane.Config) (map[string]laneStart, map[string]bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.reserved != nil || len(e.nightly) > 0 {
		return nil, nil, errors.New("a GPU reservation blocks replacing the lane set")
	}
	old := map[string]laneStart{}
	static := map[string]bool{}
	for id, l := range e.lanes {
		old[id] = l.restartConfig()
		if !l.static {
			continue
		}
		static[id] = true
		requested, present := next[id]
		if !present {
			next[id] = l.config
			continue
		}
		if requested.GPUs == "" {
			requested.GPUs = l.config.GPUs
		}
		if parallelLayoutChanged(l.config, requested) {
			requested.AutoTP = false
		}
		checked, err := requested.WithOverrides(nil, e.cfg.Engines.VLLM.DisableSleep)
		if err != nil {
			return nil, nil, err
		}
		next[id] = checked
	}
	if limit := e.cfg.Worker.MaxLanes; limit > 0 && len(next) > limit {
		return nil, nil, fmt.Errorf("MAX_LANES limit reached (%d)", limit)
	}
	return old, static, nil
}

func (e *laneEngine) apply(ctx context.Context, desired []lane.Config) (map[string]any, error) {
	next := map[string]lane.Config{}
	for _, c := range desired {
		if _, dup := next[c.LaneID()]; dup {
			return nil, fmt.Errorf("duplicate lane id %q", c.LaneID())
		}
		next[c.LaneID()] = c
	}
	old, static, err := e.snapshotApply(next)
	if err != nil {
		return nil, err
	}
	var restarted []string
	var removed []laneStart
	var added []lane.Config
	actions := []map[string]string{}
	errs := []string{}
	applyOne := func() error {
		for _, id := range slices.Sorted(maps.Keys(old)) {
			c, present := next[id]
			before := old[id]
			if present && !needsRestart(before.Config, c) {
				actions = append(actions, map[string]string{"action": "unchanged", "lane_id": id, "model": c.Model, "details": ""})
				continue
			}
			if static[id] {
				continue
			}
			if err := e.remove(ctx, id, before.Model); err != nil {
				return err
			}
			removed = append(removed, before)
			if !present {
				actions = append(actions, map[string]string{"action": "removed", "lane_id": id, "model": before.Model, "details": ""})
			}
		}
		for _, id := range slices.Sorted(maps.Keys(next)) {
			c := next[id]
			before, present := old[id]
			if static[id] || present && !needsRestart(before.Config, c) {
				continue
			}
			request := inheritedLane(c)
			if present {
				request = laneStart{Config: c}
			}
			if _, err := e.start(ctx, request, false, nil); err != nil {
				return err
			}
			added = append(added, c)
			op := "added"
			if present {
				op = "restarted"
			}
			actions = append(actions, map[string]string{"action": op, "lane_id": id, "model": c.Model, "details": ""})
		}
		for _, id := range slices.Sorted(maps.Keys(static)) {
			c, before := next[id], old[id]
			if !needsRestart(before.Config, c) {
				continue
			}
			if _, err := e.replaceLane(ctx, before, laneStart{Config: c}, false, nil); err != nil {
				return err
			}
			restarted = append(restarted, id)
			actions = append(actions, map[string]string{"action": "restarted", "lane_id": id, "model": c.Model, "details": ""})
		}
		return nil
	}
	err = applyOne()
	rolled := false
	if err != nil {
		errs = append(errs, err.Error())
		rolled = !errors.Is(err, errRestoreFailed)
		for _, id := range restarted {
			previous := old[id]
			previous.restore = true
			if _, err := e.replaceLane(ctx, laneStart{Config: next[id]}, previous, false, nil); err != nil {
				errs = append(errs, err.Error())
				rolled = false
			}
		}
		for _, c := range added {
			if err := e.remove(ctx, c.LaneID(), c.Model); err != nil {
				errs = append(errs, err.Error())
				rolled = false
			}
		}
		for _, c := range removed {
			c.restore = true
			if _, err := e.start(ctx, c, false, nil); err != nil {
				errs = append(errs, err.Error())
				rolled = false
			}
		}
	}
	e.mu.Lock()
	out := e.lanesLocked()
	e.mu.Unlock()
	return map[string]any{"success": err == nil, "actions": actions, "lanes": out, "errors": errs, "rolled_back": rolled}, nil
}

func (e *laneEngine) Command(ctx context.Context, action string, p map[string]any) (any, error) {
	if result, handled, err := e.syncCommand(ctx, action, p); handled {
		return result, err
	}
	if cal, ok := any(e).(interface {
		calibrationCommand(context.Context, string, map[string]any) (any, bool, error)
	}); ok {
		if result, handled, err := cal.calibrationCommand(ctx, action, p); handled {
			return result, err
		}
	}
	e.mu.Lock()
	calibrating := e.calibrating
	hasSlice := len(e.reserved) > 0
	e.mu.Unlock()
	if calibrating && (action == "apply_lanes" || action == "reconfigure_lane" || !hasSlice && (action == "add_lane" || action == "wake_lane")) {
		return map[string]any{"ok": false, "calibrating": true, "error": "a calibration session holds the node's GPUs"}, nil
	}
	id := strings.TrimSpace(stringField(p, "lane_id"))
	switch action {
	case "get_runtime":
		return e.Runtime(ctx)
	case "get_lanes":
		e.refreshLanes(ctx)
		e.mu.Lock()
		s := e.lanesLocked()
		e.mu.Unlock()
		return map[string]any{"lanes": s}, nil
	case "get_calibration_status":
		return map[string]any{"calibrating": calibrating}, nil
	case "add_lane":
		nightly, _ := p["nightly_gpu_budget"].(bool)
		var minimum map[int]float64
		if v, ok := p["nightly_restore_mib_by_gpu"]; ok {
			if !nightly {
				return nil, budgetError("a restore budget requires strict nightly admission")
			}
			var err error
			minimum, err = savedBudget(v)
			if err != nil {
				return nil, err
			}
		}
		raw := maps.Clone(p)
		delete(raw, "nightly_gpu_budget")
		delete(raw, "nightly_restore_mib_by_gpu")
		c, err := lane.Decode(raw)
		if err != nil {
			return nil, err
		}
		if nightly {
			budget, err := e.observeBudget(ctx, 0, minimum)
			if err != nil {
				return nil, err
			}
			return e.start(ctx, inheritedLane(c), false, budget)
		}
		return e.add(ctx, c, false)
	case "check_nightly_gpu_budget":
		needed, err := e.existingBudget(ctx, id, nil)
		return map[string]any{"ok": err == nil, "required_mib_by_gpu": needed}, err
	case "release_nightly_gpu_budget":
		e.mu.Lock()
		delete(e.nightly, id)
		e.mu.Unlock()
		return map[string]any{"ok": true}, nil
	case "delete_lane":
		expected, _ := p["expected_model"].(string)
		if _, present := p["expected_model"]; present && expected == "" {
			return nil, errors.New("expected_model must name the model to remove")
		}
		err := e.remove(ctx, id, expected)
		return map[string]any{"ok": err == nil, "lane_id": id}, err
	case "sleep_lane", "wake_lane":
		return e.sleepWake(ctx, id, action == "wake_lane", p)
	case "reconfigure_lane":
		if p["nightly_gpu_budget"] == true {
			p = maps.Clone(p)
			p["require_idle"] = true
		}
		return e.reconfigure(ctx, id, p)
	case "apply_lanes":
		raw, err := json.Marshal(p["lanes"])
		if err != nil {
			return nil, err
		}
		var rows []map[string]any
		if err := json.Unmarshal(raw, &rows); err != nil {
			return nil, err
		}
		desired := []lane.Config{}
		for _, r := range rows {
			c, err := lane.Decode(r)
			if err != nil {
				return nil, err
			}
			desired = append(desired, c)
		}
		return e.apply(ctx, desired)
	default:
		return nil, fmt.Errorf("unsupported bridge command %q", action)
	}
}
