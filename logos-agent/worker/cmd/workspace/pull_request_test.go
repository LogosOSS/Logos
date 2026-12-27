package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupPullRequest(t *testing.T, raw string) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	t.Setenv("LOGOS_REPO_SLUG", "example/project")
	t.Setenv("LOGOS_PUSH_REPO_SLUG", "bot/project")
	t.Setenv("LOGOS_SESSION_PR_REVIEWERS", "")
	t.Setenv("PATH", dir)
	t.Setenv("PULLS", raw)
	const gh = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> calls
case "$1" in
 api) printf '%s\n' "$PULLS";;
 pr)
  case "$2" in
   list) echo '[]';;
   create) echo https://github.com/example/project/pull/42;;
   edit|ready) ;;
   *) exit 2;;
  esac;;
 *) exit 3;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestClosedPullRequestPreventsEditingOrReopening(t *testing.T) {
	for _, verdict := range []string{"passed", "failed"} {
		t.Run(verdict, func(t *testing.T) {
			dir := setupPullRequest(t, `[{"number":41,"state":"closed"}]`)
			t.Setenv("LOGOS_SESSION_VERIFICATION", verdict)
			got, err := publishPR(dir, "agent/7", "release")
			if err == nil || !strings.Contains(err.Error(), "#41") || got != "" {
				t.Fatal(got, err)
			}
			calls, err := os.ReadFile(filepath.Join(dir, "calls"))
			if err != nil || !strings.Contains(string(calls), "head=bot:agent/7 -f base=release -f state=all") || strings.Contains(string(calls), "pr ") {
				t.Fatal(string(calls), err)
			}
		})
	}
}

func TestPublicationKeepsReviewerText(t *testing.T) {
	dir := setupPullRequest(t, `[{"number":41,"state":"open","html_url":"https://github.com/example/project/pull/41","draft":true,"body":"Plan\n\n<!-- logos-agent:report -->\nOld report\n<!-- /logos-agent:report -->\n\nManual test"}]`)
	t.Setenv("LOGOS_SESSION_VERIFICATION", "passed")
	got, err := publishPR(dir, "agent/7", "release")
	if err != nil || got != "https://github.com/example/project/pull/41" {
		t.Fatal(got, err)
	}
	calls, err := os.ReadFile(filepath.Join(dir, "calls"))
	if err != nil || !strings.Contains(string(calls), "pr edit 41") || !strings.Contains(string(calls), "Plan\n\n<!-- logos-agent:report -->") || !strings.Contains(string(calls), "<!-- /logos-agent:report -->\n\nManual test") || strings.Contains(string(calls), "Old report") {
		t.Fatal(string(calls), err)
	}
}

func TestClosedOrUnknownPullRequestStopsBeforePush(t *testing.T) {
	for _, verdict := range []string{"passed", "failed"} {
		for _, raw := range []string{`[{"number":41,"state":"closed"}]`, `[{"number":41,"state":"unexpected"}]`, `null`, `[{}]`} {
			t.Run(verdict+"/"+raw, func(t *testing.T) {
				dir := setupPullRequest(t, raw)
				t.Setenv("LOGOS_SESSION_VERIFICATION", verdict)
				err := preparePublication(dir, "agent/7", "release")
				if err == nil {
					t.Fatal("pre-push check passed")
				}
				if strings.Contains(raw, "closed") && err != closedPull(41) {
					t.Fatal(err)
				}
				calls, readErr := os.ReadFile(filepath.Join(dir, "calls"))
				if readErr != nil || string(calls) != "api --method GET repos/example/project/pulls -f head=bot:agent/7 -f base=release -f state=all -f sort=created -f direction=desc -F per_page=1\n" {
					t.Fatal(string(calls), readErr)
				}
			})
		}
	}
}

func TestVerificationKeepsManualNotesAndBoundsDiagnostics(t *testing.T) {
	t.Setenv("LOGOS_SESSION_VERIFICATION", "failed")
	t.Setenv("LOGOS_VERIFICATION_MODE", "repository")
	t.Setenv("LOGOS_SESSION_VERIFICATION_OUTPUT", "first\n"+strings.Repeat("line\n", 11)+reportEnd)
	old := "Before\n\ncloses #13\n\n## Verification\n\nOffline compile/type checks: **passed**.\n\n<sub>🤖 Written by bot · Logos agent session 2</sub>\n\nAfter"
	body := updateBody(old)
	if !strings.HasPrefix(body, "Before\n\n"+reportBegin) || !strings.HasSuffix(body, reportEnd+"\n\nAfter") || strings.Contains(body, "first") || strings.Contains(body, "passed") || !strings.Contains(body, "Build and test command: **failed**.") || !strings.Contains(body, "\n    "+reportEnd) || updateBody(body) != body {
		t.Fatal(body)
	}
}
