package main

import (
	"context"
	"encoding/json"
	"fmt"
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
	reserved     map[string]int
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
	return &sessionManager{w: w, github: newGitHub(), reserved: map[string]int{}, jobs: map[int64]*job{}, spent: map[string]capacity.Marker{}}
}
func (s *sessionManager) held() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, mb := range s.reserved {
		n += mb
	}
	return n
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
func (s *sessionManager) cleanupID(ctx context.Context, id int64, mb int) error {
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
			s.mu.Lock()
			s.reserved[r.ID] = mb
			s.mu.Unlock()
			if err = s.stopContainer(ctx, r); err != nil {
				return err
			}
			s.mu.Lock()
			delete(s.reserved, r.ID)
			s.mu.Unlock()
		}
	}
	return nil
}
func (s *sessionManager) cancel(ctx context.Context, id int64) (bool, error) {
	for ctx.Err() == nil {
		var row record
		if err := s.w.core.store(ctx, "get_session", record{"session_id": id}, false, &row); err != nil {
			return false, err
		}
		status := stringAt(row, "status")
		switch status {
		case "starting", "running", "paused", "finalizing", "queued":
		default:
			return false, nil
		}
		mb := int(idAt(row, "memory_mb"))
		if mb == 0 {
			mb = s.w.cfg.defaultMB
		}
		ok, err := s.transition(ctx, id, "cancelled", record{"expected_status": status, "finished_at": clockString()})
		if err != nil || !ok {
			if err != nil {
				return false, err
			}
			continue
		}
		s.mu.Lock()
		j := s.jobs[id]
		if j != nil {
			j.cancel()
		}
		s.mu.Unlock()
		recordErr := s.event(ctx, id, "status", record{"status": "cancelled"})
		if err = s.cleanupID(ctx, id, mb); err != nil {
			return false, err
		}
		if j != nil {
			select {
			case <-j.done:
			case <-ctx.Done():
				return false, ctx.Err()
			}
			if err = s.cleanupID(ctx, id, mb); err != nil {
				return false, err
			}
		}
		return true, recordErr
	}
	return false, ctx.Err()
}
func (s *sessionManager) start(ctx context.Context) error {
	s.ctx, s.stopCalls = context.WithCancel(ctx)
	if err := s.reconcile(s.ctx); err != nil {
		s.stopCalls()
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
	for _, r := range rows {
		if r.State != "running" || r.Labels["logos.agent.helper"] != "" || r.Labels["logos.agent.screenshot"] != "" {
			continue
		}
		id, err := strconv.ParseInt(r.Labels["logos.agent.session"], 10, 64)
		if err != nil {
			continue
		}
		row, err := s.get(ctx, id)
		if err == nil && supportedJob(row) && stringAt(row, "status") == "running" {
			err = s.freeze(ctx, row, "the runner is restarting")
		}
		if err != nil {
			log.Print(err)
		}
	}
}
func (s *sessionManager) reconcile(ctx context.Context) error {
	containers, err := s.w.engine.containers(ctx, true)
	if err != nil {
		return err
	}
	active := map[int64]record{}
	cancelled := map[int64]bool{}
	for _, status := range []string{"starting", "running", "paused", "finalizing"} {
		rows, err := s.rows(ctx, status)
		if err != nil {
			return err
		}
		for _, r := range rows {
			id := idAt(r, "id")
			if strings.HasPrefix(stringAt(r, "error"), "cancel_requested:") {
				stopped, err := s.cancel(ctx, id)
				if err != nil {
					return err
				}
				cancelled[id] = stopped
				continue
			}
			if !supportedJob(r) {
				return fmt.Errorf("assigned session %d requires repository workflows; keeping its containers intact", idAt(r, "id"))
			}
			active[idAt(r, "id")] = r
		}
	}
	live := map[int64]containerRow{}
	for _, r := range containers {
		id, _ := strconv.ParseInt(r.Labels["logos.agent.session"], 10, 64)
		if cancelled[id] {
			continue
		}
		if active[id] == nil || r.Labels["logos.agent.helper"] != "" || r.Labels["logos.agent.screenshot"] != "" {
			if err := s.stopContainer(ctx, r); err != nil {
				return err
			}
			continue
		}
		if _, exists := live[id]; exists {
			return fmt.Errorf("multiple agent containers for session %d", id)
		}
		live[id] = r
	}
	for id, row := range active {
		if err = s.recoverJob(ctx, id, row, live[id]); err != nil {
			return err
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
