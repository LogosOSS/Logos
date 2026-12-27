package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

func (s *sessionManager) prepareRepository(ctx context.Context, j jobFiles, row record, base string, proof record, vars map[string]string) error {
	if advisoryJob(row) {
		if !validAdvisoryJob(row) {
			return errors.New("invalid advisory session")
		}
		if fleetConfiguration(row) {
			return s.analysisCheckout(ctx, j, row, vars)
		}
		if stringAt(row, "trigger_kind") == "security-fleet" && stringAt(row, "repo_url") == "" {
			vars["LOGOS_SESSION_NO_CHECKOUT"] = "1"
			vars["LOGOS_REPO_URL"], vars["LOGOS_REPO_SLUG"] = "", ""
			return s.helper(ctx, j, vars)
		}
	}
	if err := s.repoCheckout(ctx, row, j.branch, base, proof, vars); err != nil {
		return err
	}
	if token := sessionCredential(); token != "" {
		vars["GITHUB_TOKEN"] = token
	}
	return s.helper(ctx, j, vars)
}

func (s *sessionManager) analysisCheckout(ctx context.Context, j jobFiles, row record, vars map[string]string) error {
	if row["no_push"] != true {
		return errors.New("workflow analysis requires a read-only session")
	}
	if row["repo_url"] != nil || row["repo_slug"] != nil || row["team_repository_id"] != nil {
		if !validLinkedURL(checkoutURL(row), stringAt(row, "repo_slug")) {
			return errors.New("analysis checkout URL does not match its repository")
		}
	}
	keyPath := filepath.Join(j.stateDir, "deploy_key")
	if err := os.Remove(keyPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if raw := row["workflow_analysis_target"]; raw != nil && !fleetConfiguration(row) {
		target, ok := raw.(map[string]any)
		if !ok || !commitHash.MatchString(stringAt(target, "sha")) {
			return errors.New("invalid analysis checkout commit")
		}
		vars["LOGOS_SESSION_ANALYSIS_TARGET_SHA"] = stringAt(target, "sha")
		if base := stringAt(row, "repo_base_branch"); base != "" {
			vars["LOGOS_SESSION_BASE_BRANCH"] = base
		}
	}
	var key *string
	if linked(row) {
		operation := "analysis_checkout_key"
		if fleetConfiguration(row) {
			operation = "fleet_configuration_key"
		}
		if err := s.w.core.store(ctx, operation, record{"session_id": j.id}, false, &key); err != nil {
			return err
		}
	}
	if key == nil || *key == "" {
		if fleetConfiguration(row) {
			return errors.New("fleet configuration repository changed or its deploy key is unavailable")
		}
		return s.helper(ctx, j, vars)
	}
	raw := vars["LOGOS_REPO_URL"]
	if !validLinkedURL(raw, stringAt(row, "repo_slug")) {
		return errors.New("deploy key must remain scoped to its repository")
	}
	if !sshURL(raw) {
		u, err := url.Parse(raw)
		if err != nil {
			return err
		}
		vars["LOGOS_REPO_URL"] = "ssh://git@" + u.Hostname() + u.Path
	}
	if err := writeAtomic(keyPath, []byte(*key), 0600); err != nil {
		return err
	}
	// The agent will later see its runner-owned state read-only. An unsuccessful
	// deletion must therefore stop launch even when checkout succeeded.
	checkoutErr := os.Chown(keyPath, envInt("LOGOS_AGENT_SESSION_UID", 10001), -1)
	if checkoutErr == nil {
		vars["LOGOS_SSH_DEPLOY_KEY"] = "1"
		checkoutErr = s.helper(ctx, j, vars)
	}
	return errors.Join(checkoutErr, os.Remove(keyPath))
}

func (s *sessionManager) ingestAnalysis(ctx context.Context, row record) error {
	id := idAt(row, "id")
	fail := func(msg string) error {
		return s.w.core.store(ctx, "mark_analysis_failed", record{"session_id": id, "error": msg}, true, nil)
	}
	raw, err := artifact(filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id)), "analysis.json", int64(envInt("LOGOS_AGENT_ARTIFACT_MAX_BYTES", 1<<20)))
	if errors.Is(err, os.ErrNotExist) {
		return fail("missing analysis.json")
	}
	if err != nil {
		return fail("unsafe analysis.json: " + err.Error())
	}
	var data record
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err = d.Decode(&data); err != nil || d.Decode(new(any)) != io.EOF || data == nil {
		return fail("analysis.json must contain one JSON object")
	}
	var proof any
	if row["workflow_analysis_target"] != nil {
		baseline, err := readDoc(filepath.Join(s.w.cfg.state, fmt.Sprint(id)), "checkout_baseline.json", 64<<10)
		if err == nil {
			if sha := strings.TrimSpace(stringAt(baseline, "checkout_sha")); commitHash.MatchString(sha) {
				proof = sha
			}
		}
	}
	return s.w.core.store(ctx, "submit_analysis", record{"session_id": id, "payload": data, "trusted_sha": proof}, true, nil)
}
