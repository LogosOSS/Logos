package main

import (
	"cmp"
	"context"
	"fmt"
)

const hostMarginMB = 4096

// This refusal is issued before sending a sleep request or starting a process.
type hostPressure struct {
	action              string
	required, available float64
}

func (hostPressure) ReasonCode() string { return "host-ram-pressure" }
func (p hostPressure) Error() string {
	if p.available < 0 {
		return fmt.Sprintf("Cannot %s the lane because the host RAM reading is unavailable.", p.action)
	}
	return fmt.Sprintf("Not enough host RAM to %s the lane. %.0f MiB required including reservations, %.0f MiB available.", p.action, p.required, p.available)
}

func (e *laneEngine) checkHostRAM(action string, required float64) error {
	mem := e.hostMemory()
	available, known := finiteNumber(mem["available_mb"])
	if !known || mem["source"] != "proc-meminfo" || available < 0 {
		return hostPressure{action, required, -1}
	}
	if available < required {
		return hostPressure{action, required, available}
	}
	return nil
}

// A lane can retain host allocations after a wake. Only use a process that
// has not slept and has the same tensor-parallel size as a fresh baseline.
func (e *laneEngine) loadHostMBLocked(l *managedLane) (float64, bool) {
	name, tp := l.config.Model, l.config.Engine.TP
	resident := false
	var awake, beforeSleep float64
	for _, other := range e.lanes {
		if other == l || other.exitCode != nil {
			continue
		}
		// A parallel launch can already be consuming RAM before readiness.
		if other.state != "loaded" {
			resident = resident || other.state == "starting" && other.process != nil
			continue
		}
		resident = true
		if other.config.Model != name || other.sleeping == "sleeping" {
			continue
		}
		obs := other.observation
		awake = max(awake, obs.usage.Host)
		if other.transition == "" && other.config.Engine.TP == tp && other.coldSeconds != nil && *other.coldSeconds > 0 &&
			other.wakeSeconds == nil && (other.active > 0 || obs.at.IsZero() || len(obs.models) > 0) {
			beforeSleep = max(beforeSleep, obs.usage.Host)
		}
	}
	if beforeSleep > 0 {
		return e.profileHostRAMLocked(name, tp, beforeSleep), true
	}
	return max(awake, e.hostRAMForLoadLocked(name, tp)), resident
}

// Already resident pages are deducted from MemAvailable.
func (e *laneEngine) startingHostMBLocked(except *managedLane) float64 {
	var pending float64
	for _, other := range e.lanes {
		if other != except && other.state == "starting" && other.exitCode == nil {
			peak, _ := e.loadHostMBLocked(other)
			pending += max(0, peak-other.observation.usage.Host)
		}
	}
	return pending
}

// A sleep on any GPU can spend memory promised to a different model.
func (e *laneEngine) checkAdditionalLoadLocked(l *managedLane) error {
	mb, resident := e.loadHostMBLocked(l)
	if !resident {
		return nil
	}
	return e.checkHostRAM("load", hostMarginMB+mb+e.startingHostMBLocked(l))
}

func (l *managedLane) sleepHostMB(level int, profile map[string]any) float64 {
	usage := l.observation.usage
	transient, ok := finiteNumber(profile["sleep_l1_transient_host_ram_mb"])
	if level == 2 {
		transient, ok = finiteNumber(profile["sleep_l2_transient_host_ram_mb"])
		if !ok || transient <= 0 {
			transient = hostMarginMB
			if disk, known := finiteNumber(profile["disk_size_bytes"]); known && disk > 0 {
				transient = disk / mib
			}
		}
	} else if !ok || transient <= 0 {
		var vram float64
		for _, mb := range usage.VRAM {
			vram += mb
		}
		vram = cmp.Or(vram, number(profile["loaded_vram_mb"]), number(profile["base_residency_mb"]))
		transient = max(hostMarginMB, vram-number(profile["sleeping_residual_mb"]))
	}
	// MemAvailable already reflects the lane's awake pages. The transient
	// measurement is itself the drop in MemAvailable during sleep.
	extra := number(profile["host_ram_residual_mb"]) - max(0, usage.Host)
	return hostMarginMB + max(0, transient, extra)
}

// Sleeps and new starts share host RAM even when their GPUs are disjoint.
// Wait only for the offload, never for a lane that is still draining.
func (e *laneEngine) waitForSleepLocked(ctx context.Context) error {
	for {
		sleeping := false
		for _, l := range e.lanes {
			if l.transition == "falling_asleep" {
				sleeping = true
				break
			}
		}
		if !sleeping {
			return ctx.Err()
		}
		if err := e.waitForChangeLocked(ctx); err != nil {
			return err
		}
	}
}

func (e *laneEngine) prepareSleep(ctx context.Context, l *managedLane, level int) error {
	e.mu.Lock()
	if err := e.waitForSleepLocked(ctx); err != nil {
		e.mu.Unlock()
		return err
	}
	required := l.sleepHostMB(level, e.profiles[l.config.Model]) + e.startingHostMBLocked(nil)
	l.transition = "falling_asleep"
	e.changedLocked()
	e.mu.Unlock()

	// Keep the transition until the HTTP call finishes, without holding the
	// engine lock across either the memory read or the call to vLLM.
	return e.checkHostRAM("sleep", required)
}
