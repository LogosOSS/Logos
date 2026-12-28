package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type pollState struct {
	mu        sync.Mutex
	polling   bool
	lastPass  *time.Time
	queued    int
	lastError string
}

func triggersEnabled() bool {
	return strings.TrimSpace(os.Getenv("LOGOS_AGENT_TRIGGERS_ENABLED")) == "" || enabled("LOGOS_AGENT_TRIGGERS_ENABLED")
}

// Wait for an entire pass before starting its interval. Cancellation interrupts
// active GitHub and PostgreSQL calls as well as an idle timer.
func (s *pollState) loop(ctx context.Context, interval time.Duration, pass func(context.Context) (int, error)) {
	s.mu.Lock()
	s.polling = true
	s.mu.Unlock()
	defer func() { s.mu.Lock(); s.polling = false; s.mu.Unlock() }()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		queued, err := pass(ctx)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.queued += queued
		if err != nil {
			s.lastError = err.Error()
			log.Printf("Agent polling failed: %s", err)
		} else {
			s.lastError = ""
			s.lastPass = &now
		}
		s.mu.Unlock()
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (a *agentAPI) background(ctx context.Context, d database) func() {
	live, stop := context.WithCancel(ctx)
	var workers sync.WaitGroup
	workers.Go(func() { a.runSecurityPoller(live, d) })
	if triggersEnabled() {
		if os.Getenv("LOGOS_AGENT_GITHUB_TOKEN") != "" {
			workers.Go(func() {
				a.triggers.loop(live, 2*time.Minute, func(ctx context.Context) (int, error) { return a.pollRepositories(ctx, d, time.Now().UTC()) })
			})
		}
		var analysis analysisSchedule
		var state pollState
		workers.Go(func() {
			state.loop(live, 5*time.Minute, func(ctx context.Context) (int, error) { return analysis.poll(ctx, d, &a.github, time.Now().UTC()) })
		})
	}
	return func() { stop(); workers.Wait() }
}

func (d database) activeTriggers(ctx context.Context) (int, error) {
	var n int
	err := d.QueryRowContext(ctx, "SELECT count(*) FROM agent_sessions WHERE trigger_ref IS NOT NULL AND status IN ('starting','running','paused','finalizing')").Scan(&n)
	return n, err
}

func (a *agentAPI) triggerStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		reject(w, 405, "Method Not Allowed")
		return
	}
	if _, ok := a.requireOperator(w, r); !ok {
		return
	}
	control, err := a.currentControls(r.Context(), nil, "")
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	count, err := a.store.activeTriggers(r.Context())
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	worker, err := a.store.runner(r.Context())
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	parallel := triggerCeiling(control, worker)
	a.triggers.mu.Lock()
	view := map[string]any{"enabled": triggersEnabled(), "polling": a.triggers.polling, "account": setting("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent"), "poll_interval_s": 120, "max_active_sessions": max(0, parallel), "last_pass": a.triggers.lastPass, "queued_total": a.triggers.queued, "last_error": a.triggers.lastError, "active_sessions": count}
	a.triggers.mu.Unlock()
	respond(w, 200, view)
}
