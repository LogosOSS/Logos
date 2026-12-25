package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"path/filepath"
	"strings"
)

func advisoryJob(row record) bool {
	switch stringAt(row, "trigger_kind") {
	case "security-analysis", "security-fleet", "security-fix":
		return true
	}
	return false
}

func fleetConfiguration(row record) bool {
	return stringAt(row, "trigger_kind") == "security-fleet" && (row["team_repository_id"] != nil || strings.HasSuffix(stringAt(row, "trigger_ref"), ":configuration"))
}

// Core creates these rows for offline advisory evidence or a verified patch PR.
// Their isolated agent cannot request network grants or repository broker writes.
func validAdvisoryJob(row record) bool {
	kind := stringAt(row, "trigger_kind")
	if !advisoryJob(row) || stringAt(row, "trigger_ref") == "" || (row["team_repository_id"] != nil && !fleetConfiguration(row)) || row["reaction_target"] != nil || row["reply_target"] != nil || row["deploy_to_dev"] == true || len(readStrings(row["screenshot_paths"])) != 0 {
		return false
	}
	if kind == "security-fix" {
		if row["no_push"] != false || row["open_pull_request"] != true {
			return false
		}
	} else if row["no_push"] != true || row["open_pull_request"] == true {
		return false
	}
	raw, slug := stringAt(row, "repo_url"), stringAt(row, "repo_slug")
	if fleetConfiguration(row) {
		return linked(row) && validLinkedURL(raw, slug)
	}
	if raw == "" {
		return kind == "security-fleet" && slug == ""
	}
	return validSlug(slug) && strings.EqualFold(raw, "https://github.com/"+slug+".git")
}

// Unlinked repositories cannot inherit the platform checkout or its token scope.
func supportedJob(row record) bool {
	if _, ok := row["no_push"].(bool); !ok {
		return false
	}
	if advisoryJob(row) {
		return validAdvisoryJob(row)
	}
	if stringAt(row, "trigger_kind") == "analysis" {
		return row["no_push"] == true && row["reply_target"] == nil && row["reaction_target"] == nil
	}
	if !ordinaryTrigger(row) {
		for _, key := range []string{"trigger_kind", "trigger_ref", "reply_target", "reaction_target"} {
			if row[key] != nil {
				return false
			}
		}
	}
	if row["team_repository_id"] != nil {
		return row["repo_slug"] != nil
	}
	return row["repo_slug"] == nil && row["repo_url"] == nil
}

func (s *sessionManager) settle(ctx context.Context, row record, code int, failure string) {
	if err := s.recordOutcome(ctx, idAt(row, "id"), code, failure); err != nil && ctx.Err() == nil {
		log.Printf("worker could not settle session %d: %v", idAt(row, "id"), err)
	}
}

// A competing pause still owns its container. A cancellation can leave
// an exited container behind even if the supervisor lost its transition.
func (s *sessionManager) lostSettlement(ctx context.Context, id int64, cid string, release func()) error {
	latest, err := s.get(ctx, id)
	if err != nil {
		s.releaseWhenStopped(cid, release)
		return err
	}
	switch stringAt(latest, "status") {
	case "succeeded", "failed", "cancelled":
		return s.cleanupTerminal(ctx, id, nil, release)
	default:
		release()
		return nil
	}
}

// A local session can exit between Docker unpause and the running transition.
// Only a confirmed clean exit of this container may reclaim a paused row.
func (s *sessionManager) settleExit(ctx context.Context, row record, cid string, code int) {
	if code == 0 && stringAt(row, "status") == "paused" {
		if cid == "" || stringAt(row, "container_id") != cid {
			return
		}
		id := idAt(row, "id")
		// If another resume or cancellation won, settle re-reads its result.
		_, err := s.transition(ctx, id, "running", record{"expected_status": "paused", "capacity_reason": "container exited while paused"})
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("worker could not recover exit of session %d: %v", id, err)
			}
			return
		}
	}
	s.settle(ctx, row, code, "")
}

func (s *sessionManager) recordOutcome(ctx context.Context, id int64, code int, failure string) error {
	row, err := s.get(ctx, id)
	if err != nil || row == nil {
		return err
	}
	if !supportedJob(row) {
		return errors.New("assigned session requires repository workflows")
	}
	state := stringAt(row, "status")
	mb := int(idAt(row, "memory_mb"))
	switch state {
	case "cancelled", "succeeded", "failed":
		return s.cleanupTerminal(ctx, id, nil, s.holdMemory(mb))
	case "starting", "running", "paused", "finalizing":
		if s.cancelFromJob(row) {
			return nil
		}
	default:
		return fmt.Errorf("cannot settle session in %q", state)
	}
	// A successful exit cannot take finalization away from a concurrent
	// pause. A lost container or a revoked pin must release the workspace.
	success := code == 0 && failure == ""
	if success && (state == "starting" || state == "paused") {
		return nil
	}
	if state == "running" && usesRepositorySandbox(row) {
		if err := s.serveRequests(ctx, row); err != nil && ctx.Err() != nil {
			return ctx.Err()
		}
	}
	s.collectActivity(ctx, id, row)
	if success && state == "running" {
		ok, err := s.transition(ctx, id, "finalizing", record{"expected_status": state})
		if err != nil {
			return err
		}
		if !ok {
			return s.lostSettlement(ctx, id, stringAt(row, "container_id"), s.holdMemory(mb))
		}
		state = "finalizing"
	}
	var publication record
	if success && stringAt(row, "trigger_kind") == "analysis" {
		if err = s.ingestAnalysis(ctx, row); err != nil {
			return err
		}
	}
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
	release := s.holdMemory(mb)
	target := "failed"
	if number := idAt(publication, "closed_pr_number"); success && number > 0 {
		target = "cancelled"
		fields["error"] = fmt.Sprintf("Stopped publication because pull request #%d was closed.", number)
	} else if success {
		target = "succeeded"
	}
	ok, err := s.transition(ctx, id, target, fields)
	if err != nil {
		s.releaseWhenStopped(cid, release)
		return err
	}
	if !ok {
		return s.lostSettlement(ctx, id, cid, release)
	}
	if target == "cancelled" {
		eventErr := s.event(ctx, id, "status", record{"status": target, "reason": fields["error"]})
		return errors.Join(eventErr, s.cleanupTerminal(ctx, id, nil, release))
	}
	eventErr := s.event(ctx, id, "status", record{"status": target, "exit_code": fields["exit_code"], "error": fields["error"]})
	if published := stringAt(publication, "pr_url"); published != "" {
		eventErr = errors.Join(eventErr, s.event(ctx, id, "pull_request", record{"url": published}))
	}
	if err = s.cleanupTerminal(ctx, id, nil, release); err != nil {
		return errors.Join(eventErr, err)
	}
	eventErr = errors.Join(eventErr, s.afterJob(ctx, row, publication, success))
	if success {
		eventErr = errors.Join(eventErr, s.capture(ctx, row))
	}
	return eventErr
}

func (s *sessionManager) handleMaintenance(ctx context.Context, operation string, row record) error {
	switch operation {
	case "sessions_awaiting_checks":
		return s.watchCheck(ctx, row)
	case "sessions_owing_a_replacement":
		_, err := s.retry(ctx, row, retryNote(row))
		return err
	case "sessions_owing_a_reply":
		return s.deliver(ctx, idAt(row, "id"))
	case "disposable_workspaces":
	default:
		return fmt.Errorf("unknown session maintenance operation %s", operation)
	}
	branch := stringAt(row, "base_branch")
	if branch != "" {
		protected := false
		for _, name := range strings.Split(env("LOGOS_AGENT_PROTECTED_BRANCHES", "main,develop"), ",") {
			protected = protected || branch == strings.TrimSpace(name)
		}
		if !protected {
			slug := defaultSlug(row)
			head := stringAt(row, "push_repo_slug")
			if head == "" {
				head = slug
			}
			if !validSlug(slug) || !validSlug(head) {
				return errors.New("invalid repository on disposable workspace")
			}
			owner, _, _ := strings.Cut(head, "/")
			var open []record
			err := s.github.get(ctx, slug, "/pulls", url.Values{"head": {owner + ":" + branch}, "state": {"open"}, "per_page": {"1"}}, &open)
			if err != nil {
				return err
			}
			if open == nil {
				return errors.New("expected an array of open pull requests")
			}
			if len(open) > 0 {
				return nil
			}
		}
	}
	name := stringAt(row, "volume_name")
	if idAt(row, "id") <= 0 || !strings.HasPrefix(name, "logos_agent_ws_") || strings.ContainsAny(name, "/:\\") {
		return errors.New("invalid disposable workspace generation")
	}
	return s.w.core.store(ctx, "archive_workspace", record{"workspace_id": idAt(row, "id"), "expected_volume": name}, true, nil)
}
