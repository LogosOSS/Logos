package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func (e *laneEngine) recordLivenessLocked(l *managedLane, next laneObservation, sleepProbe error) {
	if l.config.Engine.Sleep {
		var netErr net.Error
		switch {
		case sleepProbe == nil:
			l.livenessFailures = 0
		case errors.As(sleepProbe, &netErr), errors.Is(sleepProbe, io.ErrUnexpectedEOF):
			l.livenessFailures++
		}
	}
	stuck := l.livenessFailures >= 3
	if !l.observation.at.IsZero() && next.metrics["requests_running"] != nil && next.metrics["generation_tokens_total"] != nil && next.metrics["prompt_tokens_total"] != nil {
		hasWork := number(next.metrics["requests_running"]) > 0 || l.active > 0
		frozen := next.counters["generation_tokens"] <= l.observation.counters["generation_tokens"] && next.counters["prompt_tokens"] <= l.observation.counters["prompt_tokens"]
		stuck = stuck || hasWork && frozen
	}
	if !stuck || l.sleeping == "sleeping" || l.transition != "" {
		l.stuckSince = time.Time{}
	} else if l.stuckSince.IsZero() {
		l.stuckSince = next.at
	}
}

func (e *laneEngine) recoverLanes(ctx context.Context, now time.Time) {
	e.mu.Lock()
	lanes := make([]*managedLane, 0, len(e.lanes))
	requestReboot := e.cfg.Worker.AutoReboot && !e.rebootRequested && supportsGPUHostReboot(runtime.GOOS, os.Getenv("LOGOS_WORKER_BACKEND")) && !e.calibrating && e.reserved == nil && len(e.nightly) == 0 && exhaustedGPU(e.lanes)
	if requestReboot {
		e.rebootRequested = true
		e.mu.Unlock()
		e.requestStuckReboot(ctx)
		return
	}
	grace := durationEnv("LOGOS_STUCK_DURATION_SECONDS", 180*time.Second)
	for _, id := range e.order {
		l := e.lanes[id]
		// The launch loop owns starting lanes until readiness, exit or timeout.
		if l == nil || l.state == "starting" || l.transition != "" || l.stuckVRAM || l.fatal || l.recoveryAttempts >= 5 || now.Before(l.retryAfter) {
			continue
		}
		if err := e.allowedLocked(l.config, false); err != nil {
			continue
		}
		stuck := !l.stuckSince.IsZero() && now.Sub(l.stuckSince) >= grace
		if l.state == "error" || stuck {
			l.transition = "recovering"
			l.recoveryAttempts++
			l.retryAfter = now.Add(30 * time.Second)
			e.addEventLocked(l, "crash_restart_attempt", "")
			lanes = append(lanes, l)
		}
	}
	e.mu.Unlock()
	for _, l := range lanes {
		err := e.stop(l)
		if err == nil {
			_, err = e.spawn(ctx, l.restartConfig(), l.static, nil, true, true, l)
		}
		e.mu.Lock()
		if e.lanes[l.config.LaneID()] == l {
			l.transition = ""
			l.stuckSince = time.Time{}
		}
		event := "crash_restart_ok"
		detail := ""
		if err != nil {
			event = "crash_restart_failed"
			detail = err.Error()
		}
		e.addEventLocked(l, event, detail)
		e.mu.Unlock()
	}
}

func (e *laneEngine) recoveryLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			e.recoverLanes(ctx, now)
		}
	}
}

func supportsGPUHostReboot(goos, backend string) bool {
	return goos == "linux" && !strings.EqualFold(strings.TrimSpace(backend), "metal")
}

// Only failed, unrecoverable processes count toward a host reboot. A live
// sibling, a lane still restarting or a new resident vetoes the request.
func exhaustedGPU(lanes map[string]*managedLane) bool {
	stuck := false
	for _, l := range lanes {
		if l == nil || l.transition != "" || (l.state != "error" && l.state != "stopped") || (l.process != nil && l.exitCode == nil) ||
			!l.stuckVRAM && !l.fatal && l.recoveryAttempts < 5 {
			return false
		}
		stuck = stuck || l.stuckVRAM
	}
	return stuck
}

func (e *laneEngine) requestStuckReboot(ctx context.Context) {
	e.mu.Lock()
	if !e.cfg.Worker.AutoReboot || !supportsGPUHostReboot(runtime.GOOS, os.Getenv("LOGOS_WORKER_BACKEND")) || !e.rebootRequested || e.calibrating || e.reserved != nil || len(e.nightly) > 0 || !exhaustedGPU(e.lanes) {
		e.rebootRequested = false
		e.mu.Unlock()
		return
	}
	path := e.cfg.Worker.RebootSentinel
	e.mu.Unlock()
	err := notifyStuckReboot(ctx, path, func(ctx context.Context) error {
		return exec.CommandContext(ctx, "/usr/bin/sudo", "-n", "/usr/sbin/reboot").Run()
	})
	if err != nil {
		log.Printf("Could not notify the host of stuck GPU allocations: %v", err)
		e.mu.Lock()
		e.rebootRequested = false
		e.mu.Unlock()
	}
}
func notifyStuckReboot(ctx context.Context, path string, request func(context.Context) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	child, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := request(child); err == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte("reboot-requested\n"), 0644)
}
