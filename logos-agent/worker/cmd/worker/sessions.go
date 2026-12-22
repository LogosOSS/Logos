package main

import (
	"context"
	"encoding/json"
	"log"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/agent/capacity"
)

func idAt(r record, k string) int64 {
	switch v := r[k].(type) {
	case json.Number:
		n, _ := v.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	case int64:
		return v
	case int:
		return int64(v)
	default:
		return 0
	}
}
func clockString() string { return time.Now().UTC().Format(time.RFC3339Nano) }

type sessionManager struct {
	w            *worker
	ctx          context.Context
	stopCalls    context.CancelFunc
	tasks        sync.WaitGroup
	mu           sync.Mutex
	heldMB       int
	admission    sync.Mutex
	yield        sync.Mutex
	capacityMu   sync.Mutex
	brokerMu     sync.Mutex
	replyMu      sync.Mutex
	github       gitHub
	jobs         map[int64]*job
	spent        map[string]capacity.Marker
	quietSamples map[string]capacity.Marker
	quiet        time.Time
}
type job struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func newSessionManager(w *worker) *sessionManager {
	return &sessionManager{w: w, github: newGitHub(), jobs: map[int64]*job{}, spent: map[string]capacity.Marker{}}
}
func (s *sessionManager) rows(ctx context.Context, status string) ([]record, error) {
	var rows []record
	err := s.w.core.store(ctx, "sessions_in_status", record{"status": status}, false, &rows)
	return rows, err
}
func (s *sessionManager) transition(ctx context.Context, id int64, target string, fields record) (bool, error) {
	args := record{"target": target, "session_id": id}
	for k, v := range fields {
		args[k] = v
	}
	var ok bool
	err := s.w.core.store(ctx, "transition_session", args, true, &ok)
	return ok, err
}
func (s *sessionManager) event(ctx context.Context, id int64, kind string, payload record) error {
	return s.w.core.store(ctx, "add_event", record{"session_id": id, "kind": kind, "payload": payload}, true, nil)
}
func (s *sessionManager) stopContainer(ctx context.Context, row containerRow) error {
	path := "/containers/" + url.PathEscape(row.ID)
	if row.State == "paused" {
		err := s.w.engine.request(ctx, "POST", path+"/unpause", nil, nil)
		if err != nil && !statusIs(err, 404) && !statusIs(err, 409) {
			return err
		}
	}
	if row.State == "paused" || row.State == "running" {
		err := s.w.engine.request(ctx, "POST", path+"/stop?t=5", nil, nil)
		if err != nil && !statusIs(err, 404) {
			return err
		}
	}
	err := s.w.engine.request(ctx, "DELETE", path+"?force=true", nil, nil)
	if statusIs(err, 404) {
		return nil
	}
	return err
}
func (s *sessionManager) cleanupID(ctx context.Context, id int64) error {
	rows, err := s.w.engine.containers(ctx, true)
	if err != nil {
		return err
	}
	key := strconv.FormatInt(id, 10)
	for _, helper := range []bool{true, false} {
		for _, r := range rows {
			isHelper := r.Labels["logos.agent.helper"] != "" || r.Labels["logos.agent.screenshot"] != ""
			if r.Labels["logos.agent.session"] != key || isHelper != helper {
				continue
			}
			if err = s.stopContainer(ctx, r); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *sessionManager) sweepTerminal(ctx context.Context, id int64, j *job) error {
	// Only a cancellation may have a concurrent launch to wait for.
	if err := s.cleanupID(ctx, id); err != nil || j == nil {
		return err
	}
	select {
	case <-j.done:
		// Docker may have completed a create while the first pass ran.
		return s.cleanupID(ctx, id)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A terminal row is no longer visited by the scheduler. Retry independently
// of the operator request until shutdown, when reconciliation takes over.
func (s *sessionManager) cleanupTerminal(ctx context.Context, id int64, j *job, release func()) error {
	err := s.sweepTerminal(ctx, id, j)
	if err == nil {
		release()
		return nil
	}
	s.tasks.Go(func() {
		defer release()
		for wait(s.ctx, 5*time.Second) == nil {
			if s.sweepTerminal(s.ctx, id, j) == nil {
				return
			}
		}
	})
	return err
}

func (s *sessionManager) start(ctx context.Context) error {
	s.ctx, s.stopCalls = context.WithCancel(ctx)
	if err := s.reconcile(s.ctx); err != nil {
		// Earlier rows may already have supervisors or finalizers. A failed
		// start skips normal shutdown, so drain them before releasing ownership.
		s.stopCalls()
		s.tasks.Wait()
		return err
	}
	s.tasks.Go(func() { runEvery(s.ctx, s.w.cfg.scheduler, s.schedule) })
	s.tasks.Go(func() { runEvery(s.ctx, s.w.cfg.scheduler, s.watchCapacity) })
	s.tasks.Go(func() { runEvery(s.ctx, 15*time.Second, s.maintain) })
	s.tasks.Go(func() { runEvery(s.ctx, 3*time.Second, s.brokerPass) })
	return nil
}

func (s *sessionManager) stop() {
	s.stopCalls()
	s.tasks.Wait()
	ctx, stop := context.WithTimeout(context.Background(), 20*time.Second)
	defer stop()
	rows, err := s.w.engine.containers(ctx, true)
	if err != nil {
		log.Print(err)
		return
	}
	// Scheduling and supervision have stopped. Use the single ownership
	// inventory above and share the deadline across independent pauses.
	var pauses sync.WaitGroup
	for _, r := range rows {
		if r.ID == "" || r.State != "running" || r.Labels["logos.agent.helper"] != "" || r.Labels["logos.agent.screenshot"] != "" {
			continue
		}
		id, err := strconv.ParseInt(r.Labels["logos.agent.session"], 10, 64)
		if err != nil || id <= 0 || strconv.FormatInt(id, 10) != r.Labels["logos.agent.session"] {
			continue
		}
		pauses.Go(func() {
			if err := s.pauseForShutdown(ctx, id, r.ID); err != nil {
				log.Print(err)
			}
		})
	}
	pauses.Wait()
}

func (s *sessionManager) pauseForShutdown(ctx context.Context, id int64, cid string) error {
	row, err := s.get(ctx, id)
	if err != nil || idAt(row, "id") != id || !supportedJob(row) {
		return err
	}
	current := stringAt(row, "container_id")
	switch stringAt(row, "status") {
	case "running":
		if current == cid {
			return s.pauseOwned(ctx, row, "the runner is restarting")
		}
	case "starting":
		// Docker can start before the container ID is committed. Recovery
		// adopts the paused container and advances the row through running.
		if current == "" || current == cid {
			return s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/pause", nil, nil)
		}
	}
	return nil
}

func (s *sessionManager) startJob(id int64, fn func(context.Context)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs[id] != nil {
		return
	}
	ctx, cancel := context.WithCancel(s.ctx)
	j := &job{cancel: cancel, done: make(chan struct{})}
	s.jobs[id] = j
	s.tasks.Go(func() {
		defer func() { cancel(); s.mu.Lock(); delete(s.jobs, id); close(j.done); s.mu.Unlock() }()
		fn(ctx)
	})
}
func (s *sessionManager) honorCancel(ctx context.Context, rows []record) error {
	for _, r := range rows {
		if strings.HasPrefix(stringAt(r, "error"), "cancel_requested:") {
			if _, err := s.cancel(ctx, idAt(r, "id")); err != nil {
				return err
			}
		}
	}
	return nil
}
