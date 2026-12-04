package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var validSHA = regexp.MustCompile("^(?:[0-9a-f]{40}|[0-9a-f]{64})$")

func command(dir string, quiet bool, name string, args ...string) (string, error) {
	clean, err := os.MkdirTemp("", "logos-command-home-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(clean)
	gh, xdg := filepath.Join(clean, "gh"), filepath.Join(clean, "xdg")
	for _, p := range []string{gh, xdg} {
		if err = os.Mkdir(p, 0700); err != nil {
			return "", err
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	if name == "git" {
		args = append([]string{"-c", "maintenance.auto=false"}, args...)
	}
	if !quiet {
		logf("$ %s %s", name, redact(strings.Join(args, " ")))
	}
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+clean, "GH_CONFIG_DIR="+gh, "XDG_CONFIG_HOME="+xdg, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if !quiet && stdout.Len() > 0 {
		fmt.Print(redact(stdout.String()))
	}
	if stderr.Len() > 0 {
		fmt.Fprint(os.Stderr, redact(stderr.String()))
	}
	message := strings.ToLower(stderr.String())
	if strings.Contains(message, "failed to add the host to the list of known hosts") {
		return "", errors.New("SSH host key could not be persisted in the runner's known_hosts file")
	}
	if err != nil && (strings.Contains(message, "remote host identification has changed") || strings.Contains(message, "host key verification failed")) {
		return "", errors.New("SSH host key verification failed: the git host key changed or is not trusted")
	}
	if err != nil {
		return stdout.String(), fmt.Errorf("%s %s: %w", name, redact(strings.Join(args, " ")), err)
	}
	return stdout.String(), nil
}
func git(args ...string) (string, error) { return command(checkout, true, "git", args...) }
func gitSteps(steps ...[]string) error {
	for _, args := range steps {
		if _, err := git(args...); err != nil {
			return err
		}
	}
	return nil
}
func sha(ref string) string {
	s, err := git("rev-parse", "--verify", "--quiet", ref)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(s)
}
func requireSHA(ref string) (string, error) {
	s := sha(ref)
	if !validSHA.MatchString(s) {
		return "", errors.New("missing or invalid checkout reference")
	}
	return s, nil
}
func isDir(path string) bool { s, err := os.Lstat(path); return err == nil && s.IsDir() }
func copyRegular(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(to), ".session-")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, in)
	cerr := out.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	return os.Rename(out.Name(), to)
}
func transferTranscripts(source, dest string) error {
	if !isDir(source) {
		return nil
	}
	// Recreate destination components without following links left by a previous session.
	if !isDir(dest) {
		if err := os.RemoveAll(dest); err != nil {
			return err
		}
		if err := os.MkdirAll(dest, 0700); err != nil {
			return err
		}
	}
	return filepath.WalkDir(source, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(source, p)
		if err != nil {
			return err
		}
		to := filepath.Join(dest, rel)
		if d.IsDir() {
			if !isDir(to) {
				if err = os.RemoveAll(to); err != nil {
					return err
				}
				return os.Mkdir(to, 0700)
			}
			return nil
		}
		if !d.Type().IsRegular() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		return copyRegular(p, to)
	})
}
func resetHome() error {
	if err := os.RemoveAll(home()); err != nil {
		return err
	}
	if err := os.MkdirAll(home(), 0755); err != nil {
		return err
	}
	store := setting("PRE_COMMIT_HOME", filepath.Join(home(), "pre-commit"))
	if err := os.MkdirAll(store, 0755); err != nil {
		logf("could not prepare pre-commit store: %v", err)
		return nil
	}
	source := filepath.Join(setting("PRE_COMMIT_STORE", "/opt/pre-commit"), "db.db")
	if err := copyRegular(source, filepath.Join(store, "db.db")); err != nil && !errors.Is(err, os.ErrNotExist) {
		logf("could not prepare pre-commit store: %v", err)
	}
	return nil
}
func savedHome(continuing bool) error {
	transcripts := filepath.Join(home(), ".claude", "projects")
	if continuing && isDir(home()) && isDir(filepath.Join(home(), ".claude")) {
		if err := transferTranscripts(transcripts, memory); err != nil {
			return err
		}
	}
	if err := resetHome(); err != nil {
		return err
	}
	if !continuing {
		return os.RemoveAll(memory)
	}
	return transferTranscripts(memory, transcripts)
}
func askpass(token string) error {
	if token == "" {
		return nil
	}
	p, err := os.CreateTemp("", "logos-git-askpass-*.sh")
	if err != nil {
		return err
	}
	_, err = io.WriteString(p, "#!/bin/sh\ncase \"$1\" in\n Username*) printf '%s\\n' x-access-token ;;\n *) printf '%s\\n' \"$GITHUB_TOKEN\" ;;\nesac\n")
	if err == nil {
		err = p.Chmod(0700)
	}
	cerr := p.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if err = os.Setenv("GIT_ASKPASS", p.Name()); err != nil {
		return err
	}
	return os.Setenv("GIT_TERMINAL_PROMPT", "0")
}
func pushRemote() string {
	if strings.TrimSpace(os.Getenv("LOGOS_PUSH_REPO_URL")) != "" {
		return "push"
	}
	return "origin"
}
func baseRemote(base, branch string) string {
	if v := strings.TrimSpace(os.Getenv("LOGOS_CHECKOUT_FORK_URL")); v != "" {
		return v
	}
	if pushRemote() == "push" && (base == branch || flagOn("LOGOS_SESSION_BASE_ON_FORK")) {
		return "push"
	}
	return "origin"
}
func addPush() error {
	if v := strings.TrimSpace(os.Getenv("LOGOS_PUSH_REPO_URL")); v != "" {
		_, err := git("remote", "add", "push", v)
		return err
	}
	return nil
}
func rebuild(repo string) error {
	if err := os.RemoveAll(filepath.Join(checkout, ".git")); err != nil {
		return err
	}
	if err := gitSteps([]string{"init", "--quiet"}, []string{"remote", "add", "origin", repo}); err != nil {
		return err
	}
	return addPush()
}
func login() string {
	if v := strings.TrimSpace(os.Getenv("LOGOS_AGENT_GITHUB_LOGIN")); v != "" {
		return v
	}
	return "LogosOSSAgent"
}
func identity() error {
	return gitSteps([]string{"config", "user.name", login()}, []string{"config", "user.email", login() + "@users.noreply.github.com"})
}
func remoteTip(branch string) (string, error) {
	ref := "refs/heads/" + branch
	s, err := git("ls-remote", "--exit-code", pushRemote(), ref)
	if err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 2 {
			return "", nil
		}
		return "", err
	}
	for _, line := range strings.Split(s, "\n") {
		pair := strings.Fields(line)
		if len(pair) == 2 && pair[1] == ref && validSHA.MatchString(pair[0]) {
			return pair[0], nil
		}
	}
	return "", errors.New("invalid remote branch tip")
}
func defaultBranch() string {
	if v := strings.TrimSpace(os.Getenv("LOGOS_SESSION_REPOSITORY_BRANCH")); v != "" {
		return v
	}
	s, _ := git("ls-remote", "--symref", "origin", "HEAD")
	for _, line := range strings.Split(s, "\n") {
		parts := strings.Fields(line)
		if len(parts) == 3 && parts[0] == "ref:" && parts[2] == "HEAD" {
			return strings.TrimPrefix(parts[1], "refs/heads/")
		}
	}
	return ""
}
func deepen(target, base, remote string) error {
	for depth := 0; ; depth += 250 {
		s, err := git("merge-base", "origin/"+target, "HEAD")
		if err == nil && strings.TrimSpace(s) != "" {
			return nil
		}
		if depth >= 5000 {
			return fmt.Errorf("no merge base between origin/%s and HEAD within 5000 commits", target)
		}
		if err = gitSteps([]string{"fetch", "--deepen=250", remote, base}, []string{"fetch", "--deepen=250", "origin", target + ":refs/remotes/origin/" + target}); err != nil {
			return err
		}
	}
}
func prepare(r document) error {
	branch, err := required("LOGOS_SESSION_BRANCH")
	if err != nil {
		return err
	}
	base := setting("LOGOS_SESSION_BASE_BRANCH", "main")
	if flagOn("LOGOS_SESSION_NO_CHECKOUT") {
		if err = savedHome(false); err != nil {
			return err
		}
		if err = os.RemoveAll(checkout); err != nil {
			return err
		}
		if err = os.MkdirAll(checkout, 0755); err != nil {
			return err
		}
		if err = gitSteps([]string{"init", "-b", branch}, []string{"-c", "user.name=LogosOSSAgent", "-c", "user.email=agent@example.org", "commit", "--allow-empty", "-m", "Evidence-only session"}); err != nil {
			return err
		}
		head, err := requireSHA("HEAD")
		if err != nil {
			return err
		}
		r["checkout_sha"], r["checkout_comparison_sha"], r["checkout_branch_sha"], r["checkout_pr_base_branch"] = head, head, "", base
		return nil
	}
	repo, err := required("LOGOS_REPO_URL")
	if err != nil {
		return err
	}
	if err = askpass(os.Getenv("GITHUB_TOKEN")); err != nil {
		return err
	}
	if err = savedHome(flagOn("LOGOS_SESSION_CONTINUE")); err != nil {
		return err
	}
	pinned := os.Getenv("LOGOS_SESSION_ANALYSIS_TARGET_SHA")
	if pinned != "" && (!validSHA.MatchString(pinned) || len(pinned) != 40) {
		return errors.New("invalid pinned workflow analysis SHA")
	}
	remote := baseRemote(base, branch)
	reading := strings.HasPrefix(base, "refs/")
	cloned := !isDir(checkout) || !isDir(filepath.Join(checkout, ".git"))
	if cloned {
		if err = os.RemoveAll(checkout); err != nil {
			return err
		}
		args := []string{"clone", "--depth", "50"}
		if !reading && remote == "origin" && pinned == "" {
			args = append(args, "--branch", base)
		}
		if _, err = command("/tmp", true, "git", append(args, "--", repo, checkout)...); err != nil {
			return err
		}
		if err = addPush(); err != nil {
			return err
		}
	} else if err = rebuild(repo); err != nil {
		return err
	}
	if pinned != "" {
		if _, err = git("fetch", "--depth", "1", "--no-tags", "origin", pinned); err != nil {
			return err
		}
		if sha("FETCH_HEAD") != pinned {
			return errors.New("fetched a different commit than the pinned analysis SHA")
		}
		if err = gitSteps([]string{"reset", "--hard", pinned}, []string{"clean", "-fdx"}); err != nil {
			return err
		}
	} else if reading || !cloned || remote != "origin" {
		target := "origin/" + base
		if reading || remote != "origin" {
			target = "FETCH_HEAD"
		}
		if err = gitSteps([]string{"fetch", "--depth", "50", remote, base}, []string{"reset", "--hard", target}); err != nil {
			return err
		}
		_, _ = git("clean", "-fdx")
	}
	target := ""
	haveTarget := false
	if pinned == "" {
		target = defaultBranch()
		if target != "" {
			_, err = git("fetch", "--depth", "50", "origin", target+":refs/remotes/origin/"+target)
			haveTarget = err == nil
		}
	}
	if err = identity(); err != nil {
		return err
	}
	if _, err = git("checkout", "-B", branch); err != nil {
		return err
	}
	if haveTarget {
		if err = deepen(target, base, remote); err != nil {
			return err
		}
	}
	head, err := requireSHA("HEAD")
	if err != nil {
		return err
	}
	r["checkout_sha"] = head
	if pinned != "" {
		r["checkout_branch_sha"], r["checkout_comparison_sha"], r["checkout_pr_base_branch"] = "", pinned, base
		return nil
	}
	tip, err := remoteTip(branch)
	if err != nil {
		return err
	}
	if tip != "" && tip != head {
		return errors.New("the existing session branch differs from the prepared checkout; prepare its current tip")
	}
	r["checkout_branch_sha"] = tip
	comparison, prbase, err := comparisonBase(base, branch, tip, head)
	if err != nil {
		return err
	}
	r["checkout_comparison_sha"], r["checkout_pr_base_branch"] = comparison, prbase
	return nil
}
