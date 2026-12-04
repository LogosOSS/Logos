package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
)

// Unlinked platform sessions have no linked-repository broker,
// screenshot capture or follow-up delivery. The same predicate is applied by
// Core under the admission lock and checked here before recovering an old row.
func platformManual(row record) bool {
	_, ok := row["no_push"].(bool)
	if !ok {
		return false
	}
	for _, key := range []string{"trigger_kind", "trigger_ref", "reply_target", "reaction_target", "team_repository_id", "repo_url", "repo_slug"} {
		if row[key] != nil {
			return false
		}
	}
	switch paths := row["screenshot_paths"].(type) {
	case nil:
		return true
	case []any:
		return len(paths) == 0
	case []string:
		return len(paths) == 0
	default:
		return false
	}
}

func (s *sessionManager) settle(ctx context.Context, row record, code int, failure string) {
	if err := s.recordOutcome(ctx, idAt(row, "id"), code, failure); err != nil && ctx.Err() == nil {
		log.Printf("worker could not settle session %d: %v", idAt(row, "id"), err)
	}
}

func (s *sessionManager) recordOutcome(ctx context.Context, id int64, code int, failure string) error {
	row, err := s.get(ctx, id)
	if err != nil || row == nil {
		return err
	}
	if !platformManual(row) {
		return errors.New("assigned session requires repository workflows")
	}
	state := stringAt(row, "status")
	mb := int(idAt(row, "memory_mb"))
	if mb == 0 {
		mb = s.w.cfg.defaultMB
	}
	switch state {
	case "cancelled", "succeeded", "failed":
		return s.cleanupID(ctx, id, mb)
	case "paused":
		return nil
	case "starting", "running", "finalizing":
	default:
		return fmt.Errorf("cannot settle session in %q", state)
	}
	s.collectActivity(ctx, id, row)
	success := code == 0 && failure == ""
	if success && state == "starting" {
		return nil
	}
	if success && state == "running" {
		ok, err := s.transition(ctx, id, "finalizing", record{"expected_status": state})
		if err != nil || !ok {
			return err
		}
		state = "finalizing"
	}
	var publication record
	if success && row["no_push"] != true {
		publication, err = s.finishRepository(ctx, row)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			success, failure = false, err.Error()
		}
	}
	fields := record{"expected_status": state, "finished_at": clockString(), "exit_code": nil}
	if published := stringAt(publication, "pr_url"); published != "" {
		fields["pr_url"] = published
	}
	if code >= 0 {
		fields["exit_code"] = code
	}
	data, _ := readDoc(filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id)), "result.json", 1<<20)
	if failure == "" {
		failure = stringAt(data, "error")
	}
	if failure != "" {
		msg := []rune(failure)
		fields["error"] = string(msg[:min(4000, len(msg))])
	}
	for _, k := range []string{"tokens_in", "tokens_out"} {
		if v, ok := data[k].(json.Number); ok {
			if n, err := v.Int64(); err == nil && n >= 0 {
				fields[k] = n
			}
		}
	}
	if v, ok := data["cost_usd"].(json.Number); ok {
		if n, err := v.Float64(); err == nil && n >= 0 {
			fields["cost_usd"] = n
		}
	}
	cid := stringAt(row, "container_id")
	if cid != "" {
		s.mu.Lock()
		s.reserved[cid] = mb
		s.mu.Unlock()
	}
	target := "failed"
	if success {
		target = "succeeded"
	}
	ok, err := s.transition(ctx, id, target, fields)
	if err != nil {
		return err
	}
	if !ok {
		latest, err := s.get(ctx, id)
		if err != nil {
			return err
		}
		switch stringAt(latest, "status") {
		case "succeeded", "failed", "cancelled":
		default:
			return nil
		}
	}
	var eventErr error
	if ok {
		eventErr = s.event(ctx, id, "status", record{"status": target, "exit_code": fields["exit_code"], "error": fields["error"]})
		if published := stringAt(publication, "pr_url"); published != "" {
			eventErr = errors.Join(eventErr, s.event(ctx, id, "pull_request", record{"url": published}))
		}
	}
	if err = s.cleanupID(ctx, id, mb); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.reserved, cid)
	s.mu.Unlock()
	return eventErr
}

func (s *sessionManager) handleMaintenance(ctx context.Context, operation string, row record) error {
	if operation != "disposable_workspaces" {
		return fmt.Errorf("assigned session %d requires repository follow-up for %s", idAt(row, "id"), operation)
	}
	branch := stringAt(row, "base_branch")
	if branch != "" {
		protected := false
		for _, name := range strings.Split(env("LOGOS_AGENT_PROTECTED_BRANCHES", "main,develop"), ",") {
			protected = protected || branch == strings.TrimSpace(name)
		}
		// A checkout with possible unpublished or active PR work must be kept
		// until the repository worker can establish its precise state.
		if !protected {
			return nil
		}
	}
	name := stringAt(row, "volume_name")
	if idAt(row, "id") <= 0 || !strings.HasPrefix(name, "logos_agent_ws_") || strings.ContainsAny(name, "/:\\") {
		return errors.New("invalid disposable workspace generation")
	}
	return s.w.core.store(ctx, "archive_workspace", record{"workspace_id": idAt(row, "id"), "expected_volume": name}, true, nil)
}
