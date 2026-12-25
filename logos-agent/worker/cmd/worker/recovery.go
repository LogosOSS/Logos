package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
)

// Remove abandoned containers without resuming paused work. A lost removal
// reply is safe only when the container is gone, stopped, or fully budgeted.
func (s *sessionManager) recoverLeftover(ctx context.Context, cid string, active bool) error {
	if cid == "" {
		return fmt.Errorf("cannot account for a managed container without an ID")
	}
	path := "/containers/" + url.PathEscape(cid)
	err := s.w.engine.request(ctx, "DELETE", path+"?force=true", nil, nil)
	if err == nil || statusIs(err, 404) {
		return nil
	}
	var info struct {
		State      struct{ Status string }
		HostConfig struct{ Memory int64 }
	}
	err = s.w.engine.request(ctx, "GET", path+"/json", nil, &info)
	if statusIs(err, 404) {
		return nil
	}
	if err != nil {
		return err
	}
	switch info.State.Status {
	case "created", "exited", "dead":
		return nil
	}
	// A surviving helper could repeat publication alongside its replacement.
	if active {
		return fmt.Errorf("helper %s is still active during session recovery", cid)
	}
	limit := info.HostConfig.Memory
	if limit <= 0 {
		return fmt.Errorf("cannot establish the memory limit of leftover container %s", cid)
	}
	const mib = 1 << 20
	s.releaseWhenStopped(cid, s.holdMemory(int(1+(limit-1)/mib)))
	return nil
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
			if cancelRequested(r) {
				stopped, err := s.cancel(ctx, id)
				if err != nil {
					return err
				}
				cancelled[id] = stopped
				continue
			}
			if !supportedJob(r) {
				if r["trigger_kind"] == nil && r["team_repository_id"] == nil && (r["repo_slug"] != nil || r["repo_url"] != nil) {
					return fmt.Errorf("assigned session %d has repository data but no repository link, keeping its containers intact", id)
				}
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
			if err := s.recoverLeftover(ctx, r.ID, active[id] != nil); err != nil {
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

func (s *sessionManager) recoverJob(ctx context.Context, id int64, row record, c containerRow) error {
	status := stringAt(row, "status")
	if c.ID == "" {
		switch status {
		case "starting":
			_, err := os.Stat(filepath.Join(s.w.cfg.state, fmt.Sprint(id), "agent-create-intent"))
			if errors.Is(err, os.ErrNotExist) {
				s.startJob(id, func(ctx context.Context) { s.launch(ctx, row) })
				return nil
			}
		case "finalizing":
			s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, 0, "") })
			return nil
		}
		s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, -1, "the session container disappeared") })
		return nil
	}
	fields := record{"container_id": c.ID}
	if stringAt(row, "branch_name") == "" {
		fields["branch_name"] = branchName(id, stringAt(row, "workspace_name"))
	}
	if c.State == "created" {
		if status != "starting" {
			s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, -1, "container was created but never started") })
			return nil
		}
		if err := s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(c.ID)+"/start", nil, nil); err != nil {
			return s.recoveredStartFailure(ctx, row, c, err)
		}
		c.State = "running"
	}
	if c.State == "running" || c.State == "paused" {
		target := c.State
		if status == "starting" && target == "paused" {
			ok, err := s.transition(ctx, id, "running", fields)
			if err != nil {
				return err
			}
			if !ok {
				return s.stopContainer(ctx, c)
			}
		}
		if status != target || stringAt(row, "container_id") != c.ID {
			ok, err := s.transition(ctx, id, target, fields)
			if err != nil {
				return err
			}
			if !ok {
				return s.stopContainer(ctx, c)
			}
		}
		s.startJob(id, func(ctx context.Context) { s.supervise(ctx, id, c.ID) })
		return nil
	}
	if status == "starting" {
		ok, err := s.transition(ctx, id, "running", fields)
		if err != nil {
			return err
		}
		if !ok {
			return s.stopContainer(ctx, c)
		}
	}
	s.startJob(id, func(ctx context.Context) { s.supervise(ctx, id, c.ID) })
	return nil
}

func (s *sessionManager) recoveredStartFailure(ctx context.Context, row record, c containerRow, err error) error {
	// A lost response may hide a successful start. Leave that decision
	// for a fresh inspection, but isolate a confirmed Docker rejection.
	var rejected *httpStatus
	if ctx.Err() != nil || !errors.As(err, &rejected) {
		return err
	}
	if cleanupErr := s.stopContainer(ctx, c); cleanupErr != nil {
		return errors.Join(err, cleanupErr)
	}
	reason := fmt.Sprintf("could not start recovered container (Docker HTTP %d)", rejected.code)
	s.startJob(idAt(row, "id"), func(ctx context.Context) { s.settle(ctx, row, -1, reason) })
	return nil
}
