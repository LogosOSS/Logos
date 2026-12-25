package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A plugin can inherit the CLI's pipes and ignore SIGTERM after its parent exits.
// Closing the pipes does not stop that plugin from changing deployment state.
func TestDockerTimeoutStopsTheWholeGroup(t *testing.T) {
	for _, tc := range []struct{ name, leader, child string }{
		{"default", "", ""},
		{"ignoresTerm", "trap '' TERM", "trap '' TERM"},
		{"orphan", "", "trap '' TERM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := fakeDocker(t, tc.leader+"\n("+tc.child+`
 echo started
 : > "$NODE_MANAGER_PROJECT_DIR/started"
 sleep 1
 : > "$NODE_MANAGER_PROJECT_DIR/late"
 ) &
 wait`)
			ctx, cancel := context.WithTimeout(t.Context(), 350*time.Millisecond)
			defer cancel()
			cmd := dockerCommand("compose")
			cmd.WaitDelay = 100 * time.Millisecond
			start := time.Now()
			stdout, _, err := runDocker(ctx, cmd, 250*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) || !fileExists(filepath.Join(root, "started")) || strings.TrimSpace(stdout) != "started" {
				t.Fatal(stdout, err)
			}
			if tc.name == "ignoresTerm" && time.Since(start) < 500*time.Millisecond {
				t.Fatal("no grace period")
			}
			time.Sleep(time.Until(start.Add(1200 * time.Millisecond)))
			if fileExists(filepath.Join(root, "late")) {
				t.Fatal("the plugin kept running after the CLI timeout")
			}
		})
	}
}

func TestDockerCommandOutput(t *testing.T) {
	fakeDocker(t, `echo out; echo err >&2; exit 3`)
	stdout, stderr, err := runDocker(t.Context(), dockerCommand("compose"), time.Second)
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 3 || stdout != "out\n" || stderr != "err\n" {
		t.Fatal(stdout, stderr, err)
	}
}

func TestDockerCommandEnvironment(t *testing.T) {
	fakeDocker(t, `echo "$NM_BASE $NM_EXTRA"`)
	t.Setenv("NM_BASE", "base")
	t.Setenv("NM_EXTRA", "old")
	out, err := docker(t.Context(), queryTimeout, map[string]string{"NM_EXTRA": "extra"}, "inspect")
	if err != nil || out != "base extra" || os.Getenv("NM_EXTRA") != "old" {
		t.Fatal(out, err)
	}
}

func TestDockerCommandTail(t *testing.T) {
	fakeDocker(t, `echo boom >&2; n=0; while [ "$n" -lt 30 ]; do echo "line $n"; n=$((n+1)); done; exit 1`)
	_, err := docker(t.Context(), queryTimeout, nil, "compose")
	if err == nil || dockerTail(err, 3) != "line 27\nline 28\nline 29" {
		t.Fatal(err)
	}
}

func TestDockerCommandDeadline(t *testing.T) {
	fakeDocker(t, `exec sleep 30`)
	_, err := docker(t.Context(), 150*time.Millisecond, nil, "compose")
	if !errors.Is(err, context.DeadlineExceeded) || dockerTail(err, 12) != "the command timed out" {
		t.Fatal(err)
	}
}

func TestDockerMissingProgram(t *testing.T) {
	previous := dockerCommand
	t.Cleanup(func() { dockerCommand = previous })
	missing := filepath.Join(t.TempDir(), "missing")
	dockerCommand = func(args ...string) *exec.Cmd { return exec.Command(missing, args...) }
	if _, err := docker(t.Context(), queryTimeout, nil, "compose"); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "command not found") {
		t.Fatal(err)
	}
}
