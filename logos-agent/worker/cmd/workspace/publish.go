package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

func comparisonBase(base, branch, tip, head string) (string, string, error) {
	remote := baseRemote(base, branch)
	if tip == "" && remote == "origin" {
		return head, base, nil
	}
	target := ""
	if tip == "" {
		target = os.Getenv("LOGOS_SESSION_REPOSITORY_BRANCH")
	}
	slug := os.Getenv("LOGOS_REPO_SLUG")
	if slug != "" && tip != "" {
		raw, err := command(checkout, true, "gh", "pr", "list", "--repo", slug, "--head", branch, "--state", "open", "--json", "baseRefName")
		if err != nil {
			return "", "", err
		}
		var prs []struct {
			Base string `json:"baseRefName"`
		}
		if json.Unmarshal([]byte(raw), &prs) != nil || prs == nil {
			return "", "", errors.New("invalid pull request target list")
		}
		for _, pr := range prs {
			if pr.Base == "" || (target != "" && target != pr.Base) {
				return "", "", errors.New("could not establish a unique pull request target")
			}
			target = pr.Base
		}
	}
	target = cmp.Or(target, os.Getenv("LOGOS_SESSION_PR_BASE_BRANCH"), os.Getenv("LOGOS_SESSION_REPOSITORY_BRANCH"))
	if target == "" {
		target = defaultBranch()
	}
	if target == "" {
		return "", "", errors.New("could not establish comparison branch")
	}
	if err := gitSteps([]string{"check-ref-format", "refs/heads/" + target}, []string{"fetch", "--depth", "50", "origin", target + ":refs/remotes/origin/" + target}); err != nil {
		return "", "", err
	}
	if err := deepen(target, base, remote); err != nil {
		return "", "", err
	}
	s, err := git("merge-base", "origin/"+target, "HEAD")
	return strings.TrimSpace(s), target, err
}
func verifyToken(token string) error {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 60 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/user", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "logos-agent")
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("could not establish the identity of the push token: %w", err)
	}
	defer res.Body.Close()
	var account struct{ Login string }
	b, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(b) > 65536 || res.StatusCode != 200 || json.Unmarshal(b, &account) != nil || strings.TrimSpace(account.Login) == "" {
		return errors.New("could not establish the identity of the push token")
	}
	if !strings.EqualFold(strings.TrimSpace(account.Login), login()) {
		return errors.New("push token belongs to a different GitHub account")
	}
	return nil
}
func anchoredCheckout(branch, token string) error {
	repo, err := required("LOGOS_REPO_URL")
	if err != nil {
		return err
	}
	if isDir(home()) && isDir(filepath.Join(home(), ".claude")) {
		if err = transferTranscripts(filepath.Join(home(), ".claude", "projects"), memory); err != nil {
			return err
		}
	}
	if err = resetHome(); err != nil {
		return err
	}
	if err = verifyToken(token); err != nil {
		return err
	}
	if !isDir(checkout) {
		return errors.New("no checkout available to verify")
	}
	if _, err = os.Stat(filepath.Join(checkout, ".git")); err != nil {
		return errors.New("no checkout available to verify")
	}
	baseline := os.Getenv("LOGOS_SESSION_CHECKOUT_SHA")
	lease, exists := os.LookupEnv("LOGOS_SESSION_BRANCH_SHA")
	if !validSHA.MatchString(baseline) || !exists || (lease != "" && !validSHA.MatchString(lease)) {
		return errors.New("missing or invalid prepared checkout or branch lease")
	}
	if err = rebuild(repo); err != nil {
		return err
	}
	if err = askpass(token); err != nil {
		return err
	}
	if _, err = git("fetch", "--depth", "50", "origin", baseline); err != nil {
		if pushRemote() != "push" {
			return err
		}
		if _, err = git("fetch", "--depth", "50", "push", baseline); err != nil {
			return err
		}
	}
	if sha("FETCH_HEAD") != baseline {
		return errors.New("fetched commit differs from the prepared checkout")
	}
	if _, err = git("update-ref", "refs/heads/"+branch, baseline); err != nil {
		return err
	}
	tip, err := remoteTip(branch)
	if err != nil {
		return err
	}
	if tip != "" {
		if _, err = git("fetch", "--depth", "50", pushRemote(), branch+":refs/remotes/origin/"+branch); err != nil {
			return err
		}
	}
	if err = gitSteps([]string{"symbolic-ref", "HEAD", "refs/heads/" + branch}, []string{"reset"}); err != nil {
		return err
	}
	return identity()
}
func staged(comparison string) ([]string, error) {
	args := []string{"diff", "--cached", "--name-only", "-z", "--no-renames"}
	if comparison != "" {
		args = append(args, comparison, "--")
	}
	s, err := git(args...)
	if err != nil {
		return nil, err
	}
	if s == "" {
		return []string{}, nil
	}
	return strings.Split(strings.TrimSuffix(s, "\x00"), "\x00"), nil
}
func snapshot(r document) error {
	restoreUsage(r)
	branch, err := required("LOGOS_SESSION_BRANCH")
	if err != nil {
		return err
	}
	if err = anchoredCheckout(branch, os.Getenv("GITHUB_TOKEN")); err != nil {
		return err
	}
	comparison := os.Getenv("LOGOS_SESSION_COMPARISON_SHA")
	if !validSHA.MatchString(comparison) {
		return errors.New("invalid trusted comparison commit")
	}
	if _, err = git("fetch", "--depth", "1", "origin", comparison); err != nil {
		return err
	}
	if sha("FETCH_HEAD") != comparison {
		return errors.New("fetched comparison differs from prepared SHA")
	}
	if _, err = git("add", "-A"); err != nil {
		return err
	}
	paths, err := staged(comparison)
	if err != nil {
		return err
	}
	tree, err := git("write-tree")
	if err != nil {
		return err
	}
	r["candidate_paths"], r["candidate_tree"] = paths, strings.TrimSpace(tree)
	if len(paths) == 0 {
		r["comparison_tree"] = sha(comparison + "^{tree}")
	}
	return nil
}
func validateLease(branch, tree string) (bool, error) {
	current := sha("refs/remotes/origin/" + branch)
	if current == os.Getenv("LOGOS_SESSION_BRANCH_SHA") {
		return false, nil
	}
	if current != "" && sha(current+"^{tree}") == tree {
		parents, err := git("rev-list", "--parents", "-n", "1", current)
		if err == nil && strings.TrimSpace(parents) == current+" "+os.Getenv("LOGOS_SESSION_CHECKOUT_SHA") {
			return true, nil
		}
	}
	return false, errors.New("remote session branch changed after preparation")
}

var subjectPrefix = regexp.MustCompile("(?i)^`?logos`?\\s*:\\s*")

func subject() string {
	b, _ := readRegular(filepath.Join(artifacts(), "commit.txt"), 1024*1024)
	for _, v := range []string{string(b), os.Getenv("LOGOS_SESSION_SUBJECT")} {
		for _, line := range strings.Split(v, "\n") {
			s := strings.TrimRight(strings.Join(strings.Fields(line), " "), ".")
			s = subjectPrefix.ReplaceAllString(s, "")
			if s == "" {
				continue
			}
			rs := []rune(s)
			rs[0] = unicode.ToUpper(rs[0])
			if len(rs) > 72 {
				rs = rs[:72]
				if pos := strings.LastIndex(string(rs), " "); pos >= 0 {
					return strings.TrimRight(string(rs)[:pos], ",;:-")
				}
			}
			return string(rs)
		}
	}
	return "Update from an agent session"
}
func verificationBody() string {
	lines := []string{}
	for _, p := range strings.Split(os.Getenv("LOGOS_SESSION_CLOSES"), ",") {
		n := strings.TrimLeft(strings.TrimSpace(p), "#")
		if digits.MatchString(n) {
			lines = append(lines, "closes #"+n)
		}
	}
	body := strings.Join(lines, "\n")
	v := os.Getenv("LOGOS_SESSION_VERIFICATION")
	if v != "" {
		label := "Offline compile/type checks"
		if os.Getenv("LOGOS_VERIFICATION_MODE") == "repository" {
			label = "Build and test command"
		}
		body += "\n\n## Verification\n\n" + label + ": **" + v + "**."
		if out := os.Getenv("LOGOS_SESSION_VERIFICATION_OUTPUT"); out != "" {
			ticks := strings.Repeat("`", 3)
			body += "\n\n" + ticks + "text\n" + strings.ReplaceAll(out, ticks, "'''") + "\n" + ticks
		}
		if v != "passed" {
			body += "\n\nDraft: fix the reported failure or unavailable dependencies before requesting review."
		}
	}
	if d := strings.TrimSpace(os.Getenv("LOGOS_SESSION_DISCLOSURE")); d != "" {
		body = strings.TrimLeftFunc(strings.TrimRightFunc(body, unicode.IsSpace)+"\n\n"+d, unicode.IsSpace)
	}
	return body
}
func draftExisting(branch string) error {
	slug, err := required("LOGOS_REPO_SLUG")
	if err != nil {
		return err
	}
	raw, err := command(checkout, true, "gh", "pr", "list", "--repo", slug, "--head", branch, "--state", "open", "--json", "number,isDraft")
	if err != nil {
		return err
	}
	var prs []struct {
		Number  int
		IsDraft bool
	}
	if err = json.Unmarshal([]byte(raw), &prs); err != nil {
		return err
	}
	for _, pr := range prs {
		n := fmt.Sprint(pr.Number)
		if !pr.IsDraft {
			if _, err = command(checkout, true, "gh", "pr", "ready", n, "--repo", slug, "--undo"); err != nil {
				return err
			}
		}
		if _, err = command(checkout, true, "gh", "pr", "edit", n, "--repo", slug, "--body", verificationBody()); err != nil {
			return err
		}
	}
	return nil
}
func publishPR(branch, base string) (string, error) {
	slug, err := required("LOGOS_REPO_SLUG")
	if err != nil {
		return "", err
	}
	head := branch
	if s := strings.TrimSpace(os.Getenv("LOGOS_PUSH_REPO_SLUG")); s != "" {
		head = strings.SplitN(s, "/", 2)[0] + ":" + branch
	}
	title, body := subject(), verificationBody()
	args := []string{"pr", "create", "--repo", slug, "--base", base, "--head", head, "--title", title, "--body", body}
	if os.Getenv("LOGOS_SESSION_VERIFICATION") != "passed" {
		args = append(args, "--draft")
	}
	reviewers := strings.Split(os.Getenv("LOGOS_SESSION_PR_REVIEWERS"), ",")
	for _, name := range reviewers {
		if t := strings.TrimSpace(name); t != "" {
			args = append(args, "--reviewer", t)
		}
	}
	out, err := command(checkout, false, "gh", args...)
	if err == nil {
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, "https://") {
				return strings.TrimSpace(line), nil
			}
		}
		return "", errors.New("missing pull request URL")
	}
	out, err = command(checkout, true, "gh", "pr", "view", head, "--repo", slug, "--json", "number,url")
	if err != nil {
		return "", err
	}
	var pr struct {
		Number int
		URL    string
	}
	if json.Unmarshal([]byte(out), &pr) != nil || pr.Number <= 0 || pr.URL == "" {
		return "", errors.New("could not find existing pull request")
	}
	args = []string{"pr", "edit", fmt.Sprint(pr.Number), "--repo", slug, "--title", title, "--body", body}
	for _, name := range reviewers {
		if t := strings.TrimSpace(name); t != "" {
			args = append(args, "--add-reviewer", t)
		}
	}
	if _, err = command(checkout, true, "gh", args...); err != nil {
		return "", err
	}
	return pr.URL, nil
}
func finalize(r document) error {
	branch, err := required("LOGOS_SESSION_BRANCH")
	if err != nil {
		return err
	}
	if _, err = required("LOGOS_SESSION_TASK"); err != nil {
		return err
	}
	if _, err = required("LOGOS_REPO_URL"); err != nil {
		return err
	}
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		logf("no GitHub token provided; leaving changes uncommitted in the workspace")
		return nil
	}
	restoreUsage(r)
	verification := os.Getenv("LOGOS_SESSION_VERIFICATION")
	if verification != "passed" && verification != "failed" {
		return errors.New("invalid verification outcome")
	}
	expected, err := required("LOGOS_SESSION_VERIFIED_TREE")
	if err != nil {
		return err
	}
	base, err := required("LOGOS_SESSION_PR_BASE_BRANCH")
	if err != nil {
		return err
	}
	if err = anchoredCheckout(branch, token); err != nil {
		return err
	}
	if _, err = git("add", "-A"); err != nil {
		return err
	}
	raw, err := git("write-tree")
	if err != nil {
		return err
	}
	tree := strings.TrimSpace(raw)
	if tree != expected {
		return errors.New("checkout changed after verification; refusing to push")
	}
	already, err := validateLease(branch, tree)
	if err != nil {
		return err
	}
	paths, err := staged("")
	if err != nil {
		return err
	}
	if os.Getenv("LOGOS_AGENT_WORKFLOW_CHANGES") != "allow" {
		for _, p := range paths {
			if strings.HasPrefix(p, ".github/workflows/") {
				return errors.New("session token cannot publish CI workflow changes")
			}
		}
	}
	if verification == "failed" {
		if err = draftExisting(branch); err != nil {
			return err
		}
	}
	count := 0
	pushed := sha("refs/remotes/origin/" + branch)
	if !already && len(paths) > 0 {
		if err = gitSteps([]string{"commit", "-m", subject()}, []string{"push", "--force-with-lease=refs/heads/" + branch + ":" + os.Getenv("LOGOS_SESSION_BRANCH_SHA"), pushRemote(), branch}); err != nil {
			return err
		}
		count = len(paths)
		pushed = sha("HEAD")
	}
	r["files_changed"], r["committed"], r["verification"], r["pr_base_branch"], r["published_tree"] = count, count > 0, verification, base, tree
	if pushed != "" {
		r["pushed_sha"] = pushed
	} else {
		r["pushed_sha"] = nil
	}
	if err = atomicJSON(artifacts(), "result.json", r, true); err != nil {
		return err
	}
	if pushed != "" && (os.Getenv("LOGOS_SESSION_OPEN_PR") == "1" || verification == "failed") {
		url, err := publishPR(branch, base)
		if err != nil {
			return err
		}
		r["pr_url"] = url
	}
	return nil
}
