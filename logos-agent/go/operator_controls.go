package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

type runnerStatus struct {
	Owner   string
	Last    time.Time
	Healthy bool
	Limits  resources
}

func (d database) runner(ctx context.Context) (*runnerStatus, error) {
	return loadRunner(ctx, d)
}
func loadRunner(ctx context.Context, conn queryRow) (*runnerStatus, error) {
	var data []byte
	var s runnerStatus
	err := conn.QueryRowContext(ctx, `SELECT worker_id,last_contact,ready AND last_contact>now()-interval '30 seconds',resources FROM agent_worker_registry`).Scan(&s.Owner, &s.Last, &s.Healthy, &data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.Limits = resources{CloudRelay: true, Memory: map[int64]int64{}}
	if err = json.Unmarshal(data, &s.Limits); err != nil {
		return nil, err
	}
	if !(heartbeat{Ready: &s.Healthy, Resources: s.Limits}).valid() {
		return nil, errors.New("invalid worker resource report")
	}
	return &s, nil
}

type persistedControls struct {
	Mode     string `json:"mode"`
	Reason   string `json:"mode_reason"`
	Parallel *int64 `json:"max_parallel"`
	Memory   *int64 `json:"session_memory_mb"`
	By       string `json:"updated_by"`
}
type controlsUpdate struct {
	Mode                   *string
	Reason                 string
	Parallel, Memory       *int64
	SetParallel, SetMemory bool
}

func (d database) saveControls(ctx context.Context, u controlsUpdate, by string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO agent_controls(id,mode,mode_reason,max_parallel,session_memory_mb,updated_by,updated_at)
 VALUES(1,coalesce($1,'running'),$2,$3,$4,$5,now())
 ON CONFLICT(id) DO UPDATE SET mode=coalesce($1,agent_controls.mode),
 mode_reason=CASE WHEN $1 IS NULL THEN agent_controls.mode_reason ELSE EXCLUDED.mode_reason END,
 max_parallel=CASE WHEN $6 THEN EXCLUDED.max_parallel ELSE agent_controls.max_parallel END,
 session_memory_mb=CASE WHEN $7 THEN EXCLUDED.session_memory_mb ELSE agent_controls.session_memory_mb END,
 updated_by=EXCLUDED.updated_by,updated_at=EXCLUDED.updated_at`, u.Mode, u.Reason, u.Parallel, u.Memory, by, u.SetParallel, u.SetMemory)
	return err
}

type operatorControls struct {
	mu    sync.Mutex
	state persistedControls
	until time.Time
}

func (a *agentAPI) currentControls(ctx context.Context, update *controlsUpdate, by string) (persistedControls, error) {
	cache := &a.controlsCache
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if update != nil {
		if err := a.store.saveControls(ctx, *update, by); err != nil {
			return persistedControls{}, err
		}
		cache.until = time.Time{}
	}
	if !time.Now().Before(cache.until) {
		raw, err := a.store.workerRead(ctx, "", "get_controls", nil)
		next := persistedControls{Mode: "running"}
		if err == nil && json.Unmarshal(raw, &next) == nil {
			switch next.Mode {
			case "draining", "paused":
			default:
				next.Mode = "running"
			}
			cache.state = next
			cache.until = time.Now().Add(2 * time.Second)
		}
	}
	return cache.state, nil
}

type controlView struct {
	Mode             string `json:"mode"`
	Reason           string `json:"mode_reason"`
	By               string `json:"updated_by"`
	Paused           bool   `json:"paused"`
	Admits           bool   `json:"admits_new_sessions"`
	Parallel         int64  `json:"max_parallel"`
	Override         *int64 `json:"max_parallel_override"`
	Configured       int64  `json:"max_parallel_configured"`
	Available        int64  `json:"max_parallel_available"`
	Memory           int64  `json:"session_memory_mb"`
	MemoryOverride   *int64 `json:"session_memory_override"`
	MemoryConfigured int64  `json:"session_memory_configured"`
	Budget           *int   `json:"memory_budget_mb"`
	Host             *int   `json:"host_memory_mb"`
	Reserved         int64  `json:"memory_reserved_mb"`
}

func (a *agentAPI) runnerControls(ctx context.Context, state persistedControls, worker *runnerStatus) (controlView, error) {
	memory, err := strconv.ParseInt(setting("LOGOS_AGENT_SESSION_MEMORY_MB", "4096"), 10, 64)
	if err != nil {
		memory = 4096
	}
	view := controlView{Mode: state.Mode, Reason: state.Reason, Paused: state.Mode == "paused", Override: state.Parallel, MemoryOverride: state.Memory, MemoryConfigured: memory, By: state.By}
	if worker != nil {
		limits := worker.Limits
		view.Budget, view.Host = limits.Budget, limits.Host
		view.Configured, view.MemoryConfigured = int64(*limits.MaxParallel), int64(*limits.SessionMemory)
		data, err := a.store.workerRead(ctx, "", "reserved_memory_mb", map[string]any{"default_mb": strconv.Itoa(*limits.SessionMemory)})
		if err != nil {
			return view, err
		}
		if err = json.Unmarshal(data, &view.Reserved); err != nil {
			return view, err
		}
		view.Reserved += int64(limits.Held)
	}
	view.Memory = view.MemoryConfigured
	if state.Memory != nil {
		view.Memory = *state.Memory
	}
	view.Available = view.Configured
	if view.Budget != nil && view.Memory > 0 {
		view.Available = min(view.Available, int64(*view.Budget)/view.Memory)
	}
	view.Parallel = view.Available
	if view.Override != nil {
		view.Parallel = min(view.Parallel, *view.Override)
	}
	view.Admits = worker != nil && worker.Healthy && view.Mode == "running" && view.Parallel > 0
	return view, nil
}
func decodeControls(body io.Reader) (controlsUpdate, bool) {
	var fields map[string]any
	var u controlsUpdate
	dec := json.NewDecoder(body)
	dec.UseNumber()
	if dec.Decode(&fields) != nil || fields == nil || dec.Decode(new(any)) != io.EOF {
		return u, false
	}
	if v := fields["mode"]; v != nil {
		mode, ok := v.(string)
		if !ok || (mode != "running" && mode != "paused" && mode != "draining") {
			return u, false
		}
		u.Mode = &mode
	}
	if v, provided := fields["reason"]; provided {
		reason, ok := v.(string)
		if !ok || utf8.RuneCountInString(reason) > 200 {
			return u, false
		}
		if u.Mode != nil && *u.Mode != "running" {
			u.Reason = reason
		}
	}
	for _, field := range []struct {
		name      string
		low, high int64
		dest      **int64
		set       *bool
	}{{"max_parallel", 0, 100, &u.Parallel, &u.SetParallel}, {"session_memory_mb", 512, 1048576, &u.Memory, &u.SetMemory}} {
		if raw := fields[field.name]; raw != nil {
			n, ok := intArg(raw)
			if !ok || n < field.low || n > field.high {
				return u, false
			}
			*field.dest = &n
			*field.set = true
		}
		if raw, exists := fields["clear_"+field.name]; exists {
			clear, ok := boolArg(raw)
			if !ok {
				return u, false
			}
			if clear {
				*field.dest = nil
				*field.set = true
			}
		}
	}
	return u, true
}
func (a *agentAPI) controls(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" && r.Method != "POST" {
		w.Header().Set("Allow", "GET, POST")
		reject(w, 405, "Method Not Allowed")
		return
	}
	principal, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	var update *controlsUpdate
	if r.Method == "POST" {
		input, ok := decodeControls(r.Body)
		if !ok {
			reject(w, 422, "Invalid runner controls")
			return
		}
		if input.Mode != nil || input.SetParallel || input.SetMemory {
			update = &input
		}
	}
	state, err := a.currentControls(ctx, update, principal.name)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if update != nil {
		log.Printf("Operator %q updated agent controls: mode=%q, max_parallel=%v, memory_mb=%v", principal.name, state.Mode, limitText(state.Parallel), limitText(state.Memory))
	}
	worker, err := a.store.runner(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	view, err := a.runnerControls(ctx, state, worker)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	respond(w, 200, view)
}
func limitText(v *int64) string {
	if v == nil {
		return "default"
	}
	return fmt.Sprint(*v)
}
