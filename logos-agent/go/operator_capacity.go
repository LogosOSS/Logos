package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"time"

	"logos.local/agent/capacity"
)

func (d database) sessionCounts(ctx context.Context) (map[string]int, error) {
	rows, err := d.QueryContext(ctx, "SELECT status,count(*) FROM agent_sessions GROUP BY status")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		counts[name] = n
	}
	return counts, rows.Err()
}
func (a *agentAPI) queuedMemory(ctx context.Context, remote bool) (*int64, error) {
	raw, err := a.store.workerRead(ctx, "", "next_queued_session", map[string]any{"remote": remote})
	if err != nil {
		return nil, err
	}
	var next struct {
		Memory *int64 `json:"memory_override_mb"`
	}
	if err := json.Unmarshal(raw, &next); err != nil {
		return nil, err
	}
	return next.Memory, nil
}
func floatSetting(key string, fallback float64) float64 {
	v, err := strconv.ParseFloat(os.Getenv(key), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return fallback
	}
	return v
}
func (a *agentAPI) measuredCapacity(ctx context.Context, policy localPolicy) capacity.Reading {
	if os.Getenv("LOGOS_INTERNAL_SECRET") == "" {
		return capacity.Unknown("LOGOS_INTERNAL_SECRET not configured")
	}
	var raw json.RawMessage
	if err := a.readSnapshot(ctx, &raw); err != nil {
		if status, ok := err.(orchestratorStatus); ok {
			return capacity.Unknown(fmt.Sprintf("scheduler_state returned %d", int(status)))
		}
		return capacity.Unknown("orchestrator unreachable")
	}
	reading, err := capacity.Parse(raw, capacity.Options{Lane: policy.lane, OwnKey: policy.identity, MaxAge: time.Duration(floatSetting("LOGOS_AGENT_CAPACITY_STALE_AFTER_S", 30) * float64(time.Second))})
	if err != nil {
		return capacity.Unknown("orchestrator unreachable")
	}
	return reading
}
func (v controlView) parallelFor(override *int64) int64 {
	if override == nil {
		return v.Parallel
	}
	if v.Budget == nil {
		return 0
	}
	limit := int64(*v.Budget) / capacity.MinSessionMB
	if v.Override != nil {
		limit = min(limit, *v.Override)
	}
	return limit
}
func (v controlView) admissionReason(worker *runnerStatus, override *int64) string {
	if worker == nil || !worker.Healthy {
		return "Waiting for a healthy agent worker"
	}
	suffix := ""
	if v.Reason != "" {
		suffix = " (" + v.Reason + ")"
	}
	switch v.Mode {
	case "paused":
		return "the runner is paused" + suffix
	case "draining":
		return "the runner is draining: no new sessions" + suffix
	}
	if v.parallelFor(override) <= 0 {
		if override == nil && (v.Override == nil || *v.Override != 0) && v.Budget != nil && v.Memory > 0 && int64(*v.Budget) < v.Memory {
			host := ""
			if v.Host != nil {
				host = fmt.Sprintf(" of %d MiB on the host", *v.Host)
			}
			return fmt.Sprintf("the memory budget holds no session: %d MiB%s (worker heartbeat) holds 0 session(s) of %d MiB", *v.Budget, host, v.Memory)
		}
		return "the parallel ceiling is set to zero"
	}
	limit := int64(*v.Budget)
	if v.Host != nil {
		limit = min(limit, int64(*v.Host))
	}
	memory := v.Memory
	if override != nil {
		if *override > limit {
			return fmt.Sprintf("The requested %d MiB exceeds the worker limit of %d MiB", *override, limit)
		}
		if *override != 0 {
			memory = *override
		}
	}
	if memory > int64(*v.Budget)-v.Reserved {
		return fmt.Sprintf("the memory budget is used: %d of %d MiB are reserved, a new session needs %d MiB", v.Reserved, *v.Budget, memory)
	}
	return ""
}
func (a *agentAPI) capacityRoute(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		w.Header().Set("Allow", "GET")
		reject(w, 405, "Method Not Allowed")
		return
	}
	if _, ok := a.requireOperator(w, r); !ok {
		return
	}
	ctx := r.Context()
	policy := a.store.localModels(ctx)
	reading := a.measuredCapacity(ctx, policy)
	counts, err := a.store.sessionCounts(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	worker, err := a.store.runner(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	state, err := a.currentControls(ctx, nil, "")
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	control, err := a.runnerControls(ctx, state, worker)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	var local, remote *int64
	if counts["queued"] > 0 {
		local, err = a.queuedMemory(ctx, false)
		if err == nil {
			remote, err = a.queuedMemory(ctx, true)
		}
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
	}
	ceiling := control.parallelFor(local)
	allowed, reason := reading.Start(counts["running"], counts["paused"], int(ceiling), floatSetting("LOGOS_AGENT_START_BELOW_LOAD", 0.6))
	if blocked := control.admissionReason(worker, local); blocked != "" {
		allowed, reason = false, blocked
	}
	if !policy.OK {
		allowed, reason = false, policy.Detail
	}
	remoteBlock := ""
	if worker != nil && !worker.Limits.CloudRelay {
		remoteBlock = "The remote inference relay is not configured"
	} else {
		remoteBlock = control.admissionReason(worker, remote)
	}
	if remoteBlock == "" && counts["running"]+counts["paused"]+counts["starting"] >= int(control.parallelFor(remote)) {
		remoteBlock = "The runner has reached its parallel session limit"
	}
	contact := "No agent worker has connected"
	if worker != nil {
		status := "unavailable"
		if worker.Healthy {
			status = "online"
		}
		contact = fmt.Sprintf("Worker %s %s, last contact %s", worker.Owner, status, worker.Last.UTC().Format("2006-01-02 15:04:05 MST"))
	}
	remoteAllowed := remoteBlock == ""
	if remoteAllowed {
		remoteBlock = "Runner has room for remote sessions"
	}
	own := max(0, min(reading.OwnSlots, reading.BusySlots))
	respond(w, 200, map[string]any{"models_local_only": policy.OK, "models_detail": policy.Detail, "load": math.RoundToEven(reading.Load*1e4) / 1e4, "total_slots": reading.TotalSlots, "busy_slots": reading.BusySlots, "own_slots": own, "other_slots": max(0, reading.BusySlots-own), "sessions_running": counts["running"], "sessions_queued": counts["queued"], "sessions_paused": counts["paused"], "max_parallel": ceiling, "may_start": allowed, "reason": reason + ". " + contact, "remote_may_start": remoteAllowed, "remote_reason": remoteBlock + ". " + contact})
}
