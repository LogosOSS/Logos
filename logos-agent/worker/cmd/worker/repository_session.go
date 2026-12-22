package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"logos.local/agent/prompts"
)

func forkEnvironment(v map[string]string, slug string) error {
	if slug == "" {
		return nil
	}
	if !validSlug(slug) {
		return errors.New("invalid publication fork")
	}
	v["LOGOS_PUSH_REPO_SLUG"] = slug
	v["LOGOS_PUSH_REPO_URL"] = "https://github.com/" + slug + ".git"
	return nil
}
func (s *sessionManager) repoCheckout(ctx context.Context, row record, branch, base string, proof record, vars map[string]string) error {
	if !linked(row) || stringAt(row, "trigger_kind") == "analysis" {
		return nil
	}
	slug := stringAt(row, "repo_slug")
	if row["no_push"] == true {
		var fork *string
		if err := s.w.core.store(ctx, "published_checkout_fork", record{"workspace_id": idAt(row, "workspace_id"), "repo_slug": slug, "branch": base, "has_publication_receipt": stringAt(proof, "branch") == base}, false, &fork); err != nil {
			return err
		}
		if fork != nil && *fork != "" {
			if !validSlug(*fork) {
				return errors.New("invalid workspace checkout fork")
			}
			vars["LOGOS_CHECKOUT_FORK_URL"] = "https://github.com/" + *fork + ".git"
		}
		return nil
	}
	taken := stringAt(row, "branch_name")
	if sessionCredential() == "" || (taken != "" && !strings.HasPrefix(taken, env("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/"))) {
		return nil
	}
	fork, err := s.github.pushTarget(ctx, slug, env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent"))
	if err != nil {
		return err
	}
	var saved any
	if fork != "" {
		saved = fork
	}
	if err = s.w.core.store(ctx, "update_session", record{"session_id": idAt(row, "id"), "push_repo_slug": saved}, true, nil); err != nil {
		return err
	}
	row["push_repo_slug"] = saved
	if fork != "" {
		if strings.HasPrefix(base, env("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/")) {
			vars["LOGOS_SESSION_BASE_ON_FORK"] = "1"
		}
		if err = s.event(ctx, idAt(row, "id"), "log", record{"lines": []string{fmt.Sprintf("[github] the agent account cannot push to %s; using its fork %s", slug, fork)}}); err != nil {
			return err
		}
	}
	return forkEnvironment(vars, fork)
}
func readStrings(items any) []string {
	switch v := items.(type) {
	case []string:
		return v
	case []any:
		o := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				o = append(o, s)
			}
		}
		return o
	}
	return nil
}

func setProxyEnvironment(vars map[string]string, proxy url.URL, sid int64, token string) {
	proxy.User = url.UserPassword("session-"+strconv.FormatInt(sid, 10), token)
	proxy.Path, proxy.RawQuery, proxy.Fragment = "", "", ""
	// Only replace password characters. The configured host may itself contain '+'.
	endpoint := strings.Replace(proxy.String(), "+", "%2B", strings.Count(token, "+"))
	vars["HTTPS_PROXY"], vars["https_proxy"] = endpoint, endpoint
	bypass := "localhost,127.0.0.1"
	if model, err := url.Parse(vars["ANTHROPIC_BASE_URL"]); err == nil && model.Hostname() != "" {
		bypass = model.Hostname() + "," + bypass
	}
	vars["NO_PROXY"], vars["no_proxy"] = bypass, bypass
}

func (s *sessionManager) sessionNotes(ctx context.Context, row record, vars map[string]string) error {
	sid := idAt(row, "id")
	var notes string
	if advisoryJob(row) && stringAt(row, "repo_slug") != "" {
		notes = prompts.RepositoryNotes(nil, false, false, false)
	} else if linked(row) && stringAt(row, "trigger_kind") != "analysis" {
		var grant struct {
			Hosts        []string `json:"agent_egress_hosts"`
			Unrestricted bool     `json:"agent_egress_unrestricted"`
			MayComment   bool     `json:"agent_may_comment"`
		}
		if err := s.w.core.store(ctx, "sandbox_permissions", record{"link_id": idAt(row, "team_repository_id"), "repo_slug": stringAt(row, "repo_slug")}, false, &grant); err != nil {
			return err
		}
		vars["LOGOS_CACHE_DIR"] = "/cache"
		proxy := env("LOGOS_AGENT_EGRESS_PROXY_URL", "http://logos-agent-egress-proxy:3128")
		if proxy != "" {
			u, err := url.Parse(proxy)
			if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
				return errors.New("invalid configured egress proxy")
			}
			var raw [32]byte
			if _, err = rand.Read(raw[:]); err != nil {
				return err
			}
			token := base64.RawURLEncoding.EncodeToString(raw[:])
			sum := sha256.Sum256([]byte(token))
			if err = s.w.core.store(ctx, "update_session", record{"session_id": sid, "egress_token_hash": fmt.Sprintf("%x", sum)}, true, nil); err != nil {
				return err
			}
			setProxyEnvironment(vars, *u, sid, token)
		} else {
			grant.Hosts = nil
			grant.Unrestricted = false
		}
		notes = prompts.RepositoryNotes(grant.Hosts, grant.Unrestricted, grant.MayComment, true)
	} else {
		var settings record
		if err := s.w.core.store(ctx, "get_instructions", record{}, false, &settings); err != nil {
			return err
		}
		notes = prompts.DefaultEnvironment()
		if custom, ok := settings["environment_notes"].(string); ok {
			notes = custom
		}
	}
	vars["LOGOS_SESSION_ENVIRONMENT_NOTES"] = notes
	return s.w.core.store(ctx, "update_session", record{"session_id": sid, "environment_notes": notes}, true, nil)
}

var referenceSubject = regexp.MustCompile(`^(issue|pr|thread)-([0-9]+)`)
var claimedNumber = regexp.MustCompile(`\b[0-9]{1,9}\b`)

func (s *sessionManager) claimedIssues(ctx context.Context, row record, art string) []string {
	b, err := artifact(art, "closes.txt", 4096)
	if err != nil {
		return nil
	}
	login := env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
	slug := defaultSlug(row)
	var result []string
	seen := map[string]bool{}
	for _, number := range claimedNumber.FindAllString(string(b), -1) {
		if seen[number] {
			continue
		}
		seen[number] = true
		if len(seen) > 50 {
			break
		}
		var issue ghIssue
		if s.github.get(ctx, slug, "/issues/"+number, nil, &issue) != nil {
			continue
		}
		if issue.Pull == nil && issue.State == "open" && slices.ContainsFunc(issue.Assignees, func(v ghUser) bool { return strings.EqualFold(login, v.Login) }) {
			result = append(result, number)
		}
	}
	return result
}
func (s *sessionManager) refreshPublication(ctx context.Context, row record, art string, vars map[string]string) error {
	ref := localReference(row)
	m := referenceSubject.FindStringSubmatch(ref)
	if len(m) == 3 {
		switch m[1] {
		case "issue":
			vars["LOGOS_SESSION_SUBJECT"] = "Work on issue #" + m[2]
		case "thread":
			vars["LOGOS_SESSION_SUBJECT"] = "Answer the question on #" + m[2]
		default:
			if strings.Contains(ref, "-review-") {
				vars["LOGOS_SESSION_SUBJECT"] = "Address the review on #" + m[2]
			} else {
				vars["LOGOS_SESSION_SUBJECT"] = "Carry on with pull request #" + m[2]
			}
		}
	}
	var closes []string
	if row["open_pull_request"] == true && stringAt(row, "trigger_kind") == "issue" && len(m) == 3 && ref == "issue-"+m[2] {
		closes = append(closes, m[2])
	}
	vars["LOGOS_SESSION_CLOSES"] = strings.Join(closes, ",")
	if stringAt(row, "repo_slug") != "" {
		vars["LOGOS_SESSION_PR_REVIEWERS"] = ""
	}
	if !linked(row) {
		return nil
	}
	if row["open_pull_request"] == true {
		for _, n := range s.claimedIssues(ctx, row, art) {
			if !slices.Contains(closes, n) {
				closes = append(closes, n)
			}
		}
		vars["LOGOS_SESSION_CLOSES"] = strings.Join(closes, ",")
	}
	return forkEnvironment(vars, stringAt(row, "push_repo_slug"))
}
func ensureCache(ctx context.Context, e *engine, j *jobFiles) error {
	suffix, ok := strings.CutPrefix(j.volume, "logos_agent_ws_")
	if !ok || suffix == "" {
		return errors.New("invalid workspace volume")
	}
	j.cache = "logos_agent_cache_" + suffix
	_, err := e.volume(ctx, j.cache, map[string]string{"logos.agent.workspace-cache": stringAt(j.workspace, "name")})
	return err
}

func ensureRealDir(parent, name string, uid int) (string, error) {
	if name == "" || filepath.Base(name) != name {
		return "", errors.New("invalid directory name")
	}
	path := filepath.Join(parent, name)
	if err := os.Mkdir(path, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	if err = dir.Chown(uid, -1); err != nil {
		return "", err
	}
	return path, nil
}
