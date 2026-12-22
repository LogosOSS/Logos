//go:build dockerintegration

package main

import (
	"context"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise actual Compose replacement and recovery, without running daemon
// housekeeping against the test host. The fixture reuses the CI builder image.
func TestCoreRollbackWithDockerCompose(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// The production path is fixed in the release image. This test runs
	// on the host where the CLI can also be installed under /usr/bin.
	cli, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	original := dockerCommand
	dockerCommand = func(args ...string) *exec.Cmd { return exec.Command(cli, args...) }
	t.Cleanup(func() { dockerCommand = original })
	root := t.TempDir()
	if os.Getenv("CORE_TEST_IMAGE") == "" {
		t.Fatal("set CORE_TEST_IMAGE to a local builder image")
	}
	project := "nm-smoke-core-" + strings.ToLower(rand.Text())
	t.Setenv("NODE_MANAGER_KIND", "core")
	t.Setenv("NODE_MANAGER_PROJECT_DIR", root)
	t.Setenv("NODE_MANAGER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("NODE_MANAGER_CORE_VERIFY_TIMEOUT_S", "20")
	t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", "1")
	t.Setenv("NODE_MANAGER_POLL_INTERVAL_S", "0.1")
	e := engine{kind: "core", directory: root, project: project, file: filepath.Join(root, "compose.yaml"), envFile: filepath.Join(root, ".env")}
	if err := os.WriteFile(e.envFile, []byte("IMAGE_TAG=stable\n"), 0600); err != nil {
		t.Fatal(err)
	}
	compose := `services:
  logos-webservice:
    image: ` + project + `:${IMAGE_TAG}
    pull_policy: never
    network_mode: none
    stop_grace_period: 1s
    command: ["sh","-ec","if [ '${IMAGE_TAG}' = rejected ]; then echo fixture-failure >&2; exit 42; fi; exec sleep 120"]
`
	if err := os.WriteFile(e.file, []byte(compose), 0600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := e.compose(context.Background(), 30*time.Second, "stable", "down", "-t", "1"); err != nil {
			t.Error(err)
		}
		for _, tag := range []string{"stable", "rejected", rollbackTag} {
			if _, err := docker(context.Background(), queryTimeout, nil, "image", "rm", project+":"+tag); err != nil {
				t.Error(err)
			}
		}
	})
	for _, tag := range []string{"stable", "rejected"} {
		if _, err := docker(ctx, queryTimeout, nil, "tag", os.Getenv("CORE_TEST_IMAGE"), project+":"+tag); err != nil {
			t.Fatal(err)
		}
	}
	// A missing required source must be discovered without creating it.
	missing := filepath.Join(root, "absent")
	if exists, err := bindSourceExists(ctx, missing, project+":stable"); err != nil || exists {
		t.Fatalf("bind preflight accepted a missing source or failed: exists=%t err=%v", exists, err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("bind preflight created the source: %v", err)
	}
	if err := e.startProject(ctx, change{}, "stable"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDirectory(), "deployments")
	c := change{dir, newRecord(dir, "check", "rejected", "fixture")}
	if err := e.deployPhase(ctx, c); err != nil {
		t.Fatal(err)
	}
	// Both tags are local so the registry pull is unnecessary.
	if c.Record["rollback_images_kept"] != true || c.stringValue("previous_tag") != "stable" {
		t.Fatal(c.Record)
	}
	if err := c.advance("swapping", ""); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"verifying", "rolling_back", "done"} {
		if err := e.deployPhase(ctx, c); err != nil {
			t.Fatal(err)
		}
		rec, err := loadRecord(dir, "check")
		if err != nil {
			t.Fatal(err)
		}
		c = change{dir, rec}
		if c.stringValue("phase") != phase {
			t.Fatalf("want %s, got %v", phase, c.Record)
		}
	}
	if c.stringValue("outcome") != "rolled_back" || !strings.Contains(c.stringValue("failure_logs"), "fixture-failure") {
		t.Fatal(c.Record)
	}
	items, err := e.containers(ctx)
	if err != nil || len(items) != 1 || !items[0].State.Running || items[0].Config.Image != project+":stable" {
		t.Fatalf("previous release was not restored: %v, %v", items, err)
	}
}
