package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"logos.local/worker/device"
)

type gpuWatchdog struct {
	state    string
	start    time.Time
	failures int
	now      func() time.Time
	diagnose func(context.Context, string, map[string]any, int)
	reboot   func() error
}

func (w *gpuWatchdog) tick(ctx context.Context, health map[string]any) {
	reason, _ := health["reason_code"].(string)
	if health["healthy"] != false || !strings.HasPrefix(reason, "gpu-") {
		w.failures = 0
		return
	}
	w.failures++
	now := w.now()
	if w.failures < 3 || now.Sub(w.start) < 5*time.Minute {
		return
	}
	marker := filepath.Join(w.state, ".gpu_watchdog_last_reboot")
	if st, err := os.Stat(marker); err == nil && now.Sub(st.ModTime()) < 30*time.Minute {
		return
	}
	if err := os.MkdirAll(w.state, 0755); err != nil {
		log.Printf("GPU watchdog could not persist reboot state: %v", err)
		return
	}
	w.diagnose(ctx, w.state, health, w.failures)
	// Persist the guard first to prevent repeated reboots on a permanently bad card.
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err == nil {
		_, err = f.WriteString(now.UTC().Format(time.RFC3339))
		if err == nil {
			err = f.Sync()
		}
		_ = f.Close()
	}
	if err == nil {
		err = os.Chtimes(marker, now, now)
	}
	if err != nil {
		log.Printf("GPU watchdog could not persist rate limit: %v", err)
		return
	}
	if ctx.Err() == nil {
		if err := w.reboot(); err != nil {
			log.Printf("GPU watchdog reboot failed: %v", err)
		}
	}
}

func gpuDiagnostics(ctx context.Context, dir string, health map[string]any, n int) {
	dir = filepath.Join(dir, "gpu_watchdog_diagnostics")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return
	}
	f, err := os.Create(filepath.Join(dir, time.Now().UTC().Format("20060102T150405Z")+".log"))
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "reason_code: %s\nreason_detail: %s\nconsecutive_failures: %d\n", health["reason_code"], health["reason_detail"], n)
	for _, args := range [][]string{{device.NvidiaPath()}, {device.NvidiaPath(), "--query-gpu=index,name,memory.used,memory.total,utilization.gpu,temperature.gpu,power.draw,fan.speed", "--format=csv"}, {"/usr/bin/dmesg", "-T"}} {
		timeout, done := context.WithTimeout(ctx, 10*time.Second)
		b, err := exec.CommandContext(timeout, args[0], args[1:]...).CombinedOutput()
		done()
		fmt.Fprintf(f, "\n$ %s\n", strings.Join(args, " "))
		if err != nil {
			fmt.Fprintln(f, err)
		}
		if args[0] == "/usr/bin/dmesg" {
			var hits []string
			for line := range strings.SplitSeq(string(b), "\n") {
				lower := strings.ToLower(line)
				if strings.Contains(lower, "nvidia") || strings.Contains(lower, "nvrm") || strings.Contains(lower, "xid") {
					hits = append(hits, line)
				}
			}
			b = []byte(strings.Join(hits[max(0, len(hits)-50):], "\n"))
		}
		if len(b) > 1<<20 {
			b = b[len(b)-(1<<20):]
		}
		_, _ = f.Write(b)
	}
}

func (e *laneEngine) watchdog(ctx context.Context) {
	w := gpuWatchdog{state: cmp.Or(os.Getenv("LOGOS_STATE_DIR"), "/app/data"), start: e.started, now: time.Now, diagnose: gpuDiagnostics, reboot: rebootHost}
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			health, err := e.health.Read(ctx)
			if err == nil {
				w.tick(ctx, health)
			}
		}
	}
}
