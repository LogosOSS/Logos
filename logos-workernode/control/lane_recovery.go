package main

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

func (e *laneEngine) recordLivenessLocked(l *managedLane, next laneObservation, sleepProbe error, sleepResult bool) {
	if l.config.Engine.Sleep {
		var netErr net.Error
		switch {
		case sleepResult:
			l.livenessFailures = 0
		case errors.As(sleepProbe, &netErr):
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
	requestReboot := false
	grace := durationEnv("LOGOS_STUCK_DURATION_SECONDS", 180*time.Second)
	for _, id := range e.order {
		l := e.lanes[id]
		if l != nil && l.stuckVRAM && l.transition == "" {
			if e.cfg.Worker.AutoReboot && !e.rebootRequested && l.state == "error" {
				requestReboot = true
				e.rebootRequested = true
			}
			continue
		}
		if l == nil || l.transition != "" || l.fatal || l.recoveryAttempts >= 5 || now.Before(l.retryAfter) {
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
	if requestReboot {
		e.requestStuckReboot(ctx)
		return
	}
	for _, l := range lanes {
		err := e.stop(l)
		if err == nil {
			_, err = e.spawn(ctx, l.config, l.static, nil, true, true, l)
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

// All vLLM lanes drain before notifying the host watchdog. The sentinel also
// works in container deployments without sudo or a host init process.
func (e *laneEngine) requestStuckReboot(ctx context.Context) {
	e.mu.Lock()
	path := e.cfg.Worker.RebootSentinel
	var active []*managedLane
	for _, l := range e.lanes {
		if l.process != nil && l.exitCode == nil {
			l.transition = "stopping"
			active = append(active, l)
		}
	}
	e.mu.Unlock()
	for _, l := range active {
		_ = e.stop(l)
	}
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
