package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPullRequestPublicationAndDraftRecovery(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_ARTIFACT_DIR", dir)
	t.Setenv("LOGOS_SESSION_SUBJECT", "refresh the fixture")
	t.Setenv("LOGOS_REPO_SLUG", "example/project")
	t.Setenv("LOGOS_PUSH_REPO_SLUG", "bot/project")
	t.Setenv("LOGOS_SESSION_VERIFICATION", "failed")
	t.Setenv("LOGOS_SESSION_PR_REVIEWERS", "reviewer, , second")
	t.Setenv("PATH", dir)
	const gh = `#!/bin/sh
set -eu
test "$1" = pr
printf '%s\n' "$*" >> calls
case "$2" in
 list) echo '[{"number":3,"isDraft":false},{"number":8,"isDraft":true}]';;
 ready|edit) ;;
 create)
    case "$MODE" in
      success) echo 'https://github.com/example/project/pull/42';;
      missing) echo 'no URL';;
      *) exit 1;;
    esac;;
 view)
    if [ "$MODE" = existing ]; then
        echo '{"number":42,"url":"https://github.com/example/project/pull/42"}'
    else
        echo '{}'
    fi;;
 *) exit 2;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	calls := func() string {
		t.Helper()
		p := filepath.Join(dir, "calls")
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.Truncate(p, 0); err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if err := draftExisting(dir, "feature"); err != nil {
		t.Fatal(err)
	}
	if got := calls(); !strings.Contains(got, "pr ready 3 --repo example/project --undo") || strings.Contains(got, "pr ready 8") || strings.Count(got, "pr edit") != 2 {
		t.Fatal(got)
	}
	for _, mode := range []string{"success", "existing", "missing", "invalid"} {
		t.Setenv("MODE", mode)
		if mode == "existing" {
			t.Setenv("LOGOS_SESSION_VERIFICATION", "passed")
		}
		got, err := publishPR(dir, "feature", "main")
		args := calls()
		if mode == "missing" || mode == "invalid" {
			if err == nil || got != "" || strings.Contains(args, "pr edit") {
				t.Fatal(mode, got, err, args)
			}
			continue
		}
		if err != nil || got != "https://github.com/example/project/pull/42" || !strings.Contains(args, "--base main --head bot:feature --title Refresh the fixture") || !strings.Contains(args, "--reviewer reviewer --reviewer second") {
			t.Fatal(mode, got, err, args)
		}
		if mode == "success" && !strings.Contains(args, "--draft") {
			t.Fatal(args)
		}
		if mode == "existing" && (strings.Contains(args, "--draft") || !strings.Contains(args, "pr edit 42") || !strings.Contains(args, "--add-reviewer second")) {
			t.Fatal(args)
		}
	}
}
