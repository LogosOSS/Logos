package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
)

// The agent can write artifacts. Only data produced after it exited, by the
// trusted snapshot or publisher, can authorize an update to a workspace branch.
func (s *sessionManager) finishRepository(ctx context.Context, row record) (record, error) {
	if strings.TrimSpace(stringAt(row, "branch_name")) == "" {
		return nil, errors.New("cannot publish without a recorded session branch")
	}
	if row["team_repository_id"] != nil && !validLinkedURL(checkoutURL(row), stringAt(row, "repo_slug")) {
		return nil, errors.New("linked checkout URL does not match the authorized GitHub repository")
	}
	j, err := s.files(ctx, row)
	if err != nil {
		return nil, err
	}
	proof, err := readDoc(j.stateDir, "checkout_baseline.json", 64<<10)
	tip, ok := proof["branch_sha"].(string)
	before, comparison, base := stringAt(proof, "checkout_sha"), stringAt(proof, "comparison_sha"), stringAt(proof, "pr_base_branch")
	if err != nil || !ok || (tip != "" && !commitHash.MatchString(tip)) || !commitHash.MatchString(before) || !commitHash.MatchString(comparison) || strings.TrimSpace(base) == "" {
		return nil, errors.New("missing trusted checkout baseline; start a new session before publishing")
	}
	login := env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
	environment := map[string]string{
		"LOGOS_SESSION_ID": fmt.Sprint(j.id), "LOGOS_SESSION_BRANCH": j.branch, "LOGOS_SESSION_BASE_BRANCH": stringAt(j.workspace, "base_branch"),
		"LOGOS_SESSION_TASK": stringAt(row, "task"), "LOGOS_SESSION_OPEN_PR": "0", "LOGOS_SESSION_CLOSES": "",
		"LOGOS_SESSION_PR_REVIEWERS": env("LOGOS_AGENT_PR_REVIEWERS", "Claudia-Anthropica"), "LOGOS_REPO_URL": checkoutURL(row),
		"LOGOS_REPO_SLUG": defaultSlug(row), "LOGOS_ARTIFACT_DIR": "/artifacts", "LOGOS_AGENT_GITHUB_LOGIN": login,
		"LOGOS_AGENT_WORKFLOW_CHANGES": "allow", "LOGOS_SESSION_DISCLOSURE": disclosure(row),
		"LOGOS_SESSION_CHECKOUT_SHA": before, "LOGOS_SESSION_BRANCH_SHA": tip, "LOGOS_SESSION_COMPARISON_SHA": comparison, "LOGOS_SESSION_PR_BASE_BRANCH": base,
	}
	if row["open_pull_request"] == true {
		environment["LOGOS_SESSION_OPEN_PR"] = "1"
	}
	if err = s.refreshPublication(ctx, row, j.artDir, environment); err != nil {
		return nil, err
	}
	if credential := sessionCredential(); credential != "" {
		environment["GH_TOKEN"], environment["GITHUB_TOKEN"] = credential, credential
		if credential == os.Getenv("LOGOS_AGENT_GITHUB_TOKEN") {
			environment["LOGOS_AGENT_WORKFLOW_CHANGES"] = "deny"
		}
	}
	next := func(phase string, env map[string]string) error {
		fresh, err := s.get(ctx, j.id)
		if err != nil {
			return err
		}
		if stringAt(fresh, "status") != "finalizing" {
			return errors.New("session lost its finalization claim")
		}
		env = maps.Clone(env)
		env["LOGOS_SESSION_PHASE"] = phase
		return s.helper(ctx, j, env)
	}
	if err = next("snapshot", environment); err != nil {
		return nil, err
	}
	candidate, err := readDoc(j.artDir, "result.json", 1<<20)
	if err != nil {
		return nil, err
	}
	tree := stringAt(candidate, "candidate_tree")
	rawPaths, ok := candidate["candidate_paths"].([]any)
	if !commitHash.MatchString(tree) || !ok {
		return nil, errors.New("invalid candidate snapshot")
	}
	paths := make([]string, 0, len(rawPaths))
	for _, item := range rawPaths {
		p, ok := item.(string)
		if !ok {
			return nil, errors.New("invalid snapshot path")
		}
		paths = append(paths, p)
	}
	save := func(doc record) error {
		encoded, err := json.Marshal(doc)
		if err != nil {
			return err
		}
		return writeAtomic(filepath.Join(j.stateDir, "verification.json"), encoded, 0644)
	}
	if tip == "" && before == comparison && len(paths) == 0 && tree == stringAt(candidate, "comparison_tree") {
		line := "No changes against the prepared base; skipping verification and publication."
		if err = save(record{"tree": tree, "status": "skipped", "exit_code": nil, "output": line}); err == nil {
			err = s.event(ctx, j.id, "log", record{"text": line})
		}
		return candidate, err
	}
	b, err := json.Marshal(paths)
	if err != nil {
		return nil, err
	}
	verdict, detail, code := "passed", "", 0
	var report helperReport
	j.verification = &report
	verifyEnvironment := map[string]string{"LOGOS_VERIFICATION_PATHS": string(b), "LOGOS_VERIFICATION_TREE": tree}
	if stringAt(row, "repo_slug") != "" {
		environment["LOGOS_VERIFICATION_MODE"] = "repository"
		verifyEnvironment["LOGOS_VERIFICATION_MODE"] = "repository"
		verifyEnvironment["LOGOS_VERIFICATION_COMMAND"] = stringAt(row, "verification_command")
	}
	if err = next("verify", verifyEnvironment); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		verdict, detail, code = "failed", err.Error(), 1
	}
	if report.code != 0 {
		code = report.code
	}
	if report.output != "" {
		detail = report.output
	}
	if err = save(record{"tree": tree, "status": verdict, "exit_code": code, "output": detail}); err != nil {
		return nil, err
	}
	if err = s.event(ctx, j.id, "log", record{"text": fmt.Sprintf("Verification %s (exit %d)\n%s", verdict, code, detail)}); err != nil {
		return nil, err
	}
	environment["LOGOS_SESSION_VERIFIED_TREE"], environment["LOGOS_SESSION_VERIFICATION"], environment["LOGOS_SESSION_VERIFICATION_OUTPUT"] = tree, verdict, boundedText(detail, 4000)
	publishErr := next("finalize", environment)
	result, err := readDoc(j.artDir, "result.json", 1<<20)
	if err != nil {
		return nil, errors.Join(publishErr, err)
	}
	// Only a successful trusted helper can report that the pull request
	// closed. A failure can leave a stale or incomplete result on disk.
	if number, ok := result["closed_pr_number"].(json.Number); ok && publishErr == nil {
		id, parseErr := number.Int64()
		if parseErr != nil || id <= 0 {
			return nil, errors.New("invalid closed pull request number")
		}
		return record{"closed_pr_number": id}, nil
	}
	sha := stringAt(result, "pushed_sha")
	proven := commitHash.MatchString(sha) && stringAt(result, "published_tree") == tree && stringAt(result, "pr_base_branch") == base
	if !proven && (sha != "" || stringAt(result, "pr_url") != "") {
		return nil, errors.Join(publishErr, errors.New("finalizer returned an unverified publication"))
	}
	if proven {
		workspaceID := idAt(row, "workspace_id")
		dir := filepath.Join(s.w.cfg.state, "workspaces", fmt.Sprint(workspaceID))
		if err = os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
		receipt, _ := json.Marshal(record{"branch": j.branch, "pushed_sha": sha, "tree": tree, "pr_base_branch": base})
		if err = writeAtomic(filepath.Join(dir, "publication.json"), receipt, 0644); err != nil {
			return nil, err
		}
		if err = s.w.core.store(ctx, "set_workspace_base_branch", record{"workspace_id": workspaceID, "base_branch": j.branch}, true, nil); err != nil {
			return nil, err
		}
	}
	if publishErr != nil {
		return result, publishErr
	}
	if verdict == "failed" {
		return result, fmt.Errorf("verification failed: %s", detail)
	}
	return result, nil
}

func sessionCredential() string {
	if t := os.Getenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN"); t != "" {
		return t
	}
	return os.Getenv("LOGOS_AGENT_GITHUB_TOKEN")
}
