package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func invokeCLI(t *testing.T, want int, args ...string) (string, string) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := dispatch(args, &out, &stderr); code != want {
		t.Fatalf("%v returned %d, want %d. stdout %q, stderr %q", args, code, want, out.String(), stderr.String())
	}
	return out.String(), stderr.String()
}

func requireText(t *testing.T, text string, expected ...string) {
	t.Helper()
	for _, part := range expected {
		if !strings.Contains(text, part) {
			t.Fatalf("missing %q in %q", part, text)
		}
	}
}

func TestCLIQueueAndAttach(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	dir := filepath.Join(stateDirectory(), "deployments")
	args := []string{"deploy", "--id", "first", "--tag", "v2"}
	out, stderr := invokeCLI(t, 0, args...)
	requireText(t, out, "Deployment first is queued for tag v2")
	requireText(t, stderr, "does not answer")
	r, err := loadRecord(dir, "first")
	if err != nil || r["phase"] != "queued" {
		t.Fatal(r, err)
	}
	r["phase"] = "swapping"
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := atomicFile(filepath.Join(stateDirectory(), "heartbeat"), nil); err != nil {
		t.Fatal(err)
	}
	_, stderr = invokeCLI(t, 0, args...)
	if strings.Contains(stderr, "does not answer") {
		t.Fatal(stderr)
	}
	r, err = loadRecord(dir, "first")
	if err != nil || r["phase"] != "swapping" {
		t.Fatal(r, err)
	}
	_, stderr = invokeCLI(t, 2, "deploy", "--id", "first", "--tag", "v3")
	requireText(t, stderr, "already used for tag v2")
}

func TestCLIRefusesInvalidCommandsBeforePublication(t *testing.T) {
	for _, name := range []string{"deploy", "self-update"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
			invokeCLI(t, 2, name, "--id", "../escape", "--tag", "v2")
			invokeCLI(t, 2, name, "--id", "first", "--tag", "no spaces allowed")
			_, stderr := invokeCLI(t, 2, name, "--id", "first", "--tag", "previous")
			requireText(t, stderr, "reserved")
			if name == "deploy" {
				invokeCLI(t, 2, name, "--id", "first", "--tag", "v2", "--wait", "--until-pulled")
			}
			if entries, err := os.ReadDir(stateDirectory()); err != nil || len(entries) != 0 {
				t.Fatal(entries, err)
			}
		})
	}
	invokeCLI(t, 2)
	invokeCLI(t, 2, "wait", "", "--timeout", "0")
}

func TestCLIPing(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	invokeCLI(t, 1, "ping")
	file := filepath.Join(stateDirectory(), "heartbeat")
	if err := atomicFile(file, nil); err != nil {
		t.Fatal(err)
	}
	invokeCLI(t, 0, "ping")
	old := time.Now().Add(-120 * time.Second)
	if err := os.Chtimes(file, old, old); err != nil {
		t.Fatal(err)
	}
	invokeCLI(t, 1, "ping")
}

func TestCLIStatus(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	out, _ := invokeCLI(t, 0, "status")
	requireText(t, out, "there are no deployments yet")
	invokeCLI(t, 3, "status", "missing")
	dir := filepath.Join(stateDirectory(), "deployments")
	old := newRecord(dir, "z-first", "v1", "")
	old["requested_at"] = "2026-01-01T12:00:00Z"
	if err := saveRecord(dir, old); err != nil {
		t.Fatal(err)
	}
	r := newRecord(dir, "a-next", "v2", "")
	r["requested_at"] = "2026-01-01T12:00:01Z"
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	out, _ = invokeCLI(t, 0, "status")
	requireText(t, out, "Deployment a-next: tag v2, phase queued")
	out, _ = invokeCLI(t, 0, "status", "a-next", "--json")
	var decoded Record
	if err := json.Unmarshal([]byte(out), &decoded); err != nil || decoded["id"] != "a-next" || decoded["phase"] != "queued" {
		t.Fatal(err, out)
	}
	r["phase"] = "draining"
	r["events"] = []any{
		Record{"at": "2026-01-01T12:00:01.000000+00:00", "phase": "pulling", "note": "downloaded"},
		Record{"at": "2026-01-01T12:03:15.000000+00:00", "phase": "draining", "note": "waiting for its turn"},
	}
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	out, _ = invokeCLI(t, 0, "status", "a-next")
	requireText(t, out, "Deployment a-next: tag v2, phase draining", "[12:00:01] pulling: downloaded", "[12:03:15] draining: waiting for its turn")
}

func TestCLIFollow(t *testing.T) {
	for _, tc := range []struct {
		name, mode, ending, failure string
		code                        int
	}{
		{"success", "--wait", "succeeded", "", 0},
		{"unchanged", "--wait", "unchanged", "", 0},
		{"rollback", "--wait", "rolled_back", "verify_failed", 10},
		{"failed", "--wait", "failed", "pull_failed", 11},
		{"attached", "wait", "succeeded", "", 0},
		{"downloaded", "--until-pulled", "", "", 0},
		{"quick", "--until-pulled", "succeeded", "", 0},
		{"pullFailed", "--until-pulled", "failed", "pull_failed", 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
			invokeCLI(t, 0, "deploy", "--id", "first", "--tag", "v2")
			dir := filepath.Join(stateDirectory(), "deployments")
			r, err := loadRecord(dir, "first")
			if err != nil || r["phase"] != "queued" {
				t.Fatal(r, err)
			}
			args := []string{"deploy", "--id", "first", "--tag", "v2", tc.mode}
			if tc.mode == "wait" {
				args = []string{"wait", "first"}
			}
			synctest.Test(t, func(t *testing.T) {
				time.AfterFunc(time.Second, func() {
					r["phase"] = "draining"
					if tc.ending != "" {
						r["phase"], r["outcome"], r["message"] = "done", tc.ending, "ending details"
					}
					if tc.failure != "" {
						r["failure"], r["failure_logs"] = tc.failure, "fixture error"
					}
					r["events"] = []any{Record{"at": "2026-01-01T12:00:01Z", "phase": "pulling", "note": "pulled v2"}}
					if err := saveRecord(dir, r); err != nil {
						t.Error(err)
					}
				})
				out, _ := invokeCLI(t, tc.code, args...)
				requireText(t, out, "pulling: pulled v2")
				if tc.ending == "" {
					requireText(t, out, "The image of deployment first is on the host", "node-manager wait first")
					if saved, err := loadRecord(dir, "first"); err != nil || saved["phase"] != "draining" {
						t.Fatal(saved, err)
					}
					return
				}
				requireText(t, out, "Deployment first: "+tc.ending, "ending details")
				if strings.Contains(out, "is on the host") {
					t.Fatal(out)
				}
				if tc.failure != "" {
					requireText(t, out, "fixture error")
					hidden, _ := invokeCLI(t, tc.code, append(args, "--no-logs")...)
					plain, _ := invokeCLI(t, 0, "status", "first")
					if strings.Contains(hidden+plain, "fixture error") {
						t.Fatal(hidden, plain)
					}
					shown, _ := invokeCLI(t, 0, "status", "first", "--logs")
					requireText(t, shown, "fixture error")
				}
			})
		})
	}
}

func TestCLIWaitTimeout(t *testing.T) {
	for _, mode := range []string{"--wait", "--until-pulled"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				_, stderr := invokeCLI(t, 3, "wait", "missing", "--timeout", "5")
				requireText(t, stderr, "there is no deployment missing")
				_, stderr = invokeCLI(t, 12, "deploy", "--id", "first", "--tag", "v2", mode, "--timeout", "30")
				requireText(t, stderr, "node-manager wait first")
				if mode == "--until-pulled" {
					requireText(t, stderr, "did not pull the image within 30 s")
				}
				if r, err := loadRecord(filepath.Join(stateDirectory(), "deployments"), "first"); err != nil || r["phase"] != "queued" {
					t.Fatal(r, err)
				}
			})
		})
	}
}

func TestCLISelfUpdateStatus(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	dir := filepath.Join(stateDirectory(), "self-update")
	out, _ := invokeCLI(t, 0, "self-update-status")
	requireText(t, out, "there are no self-updates yet")
	invokeCLI(t, 3, "self-update-status", "missing")
	invokeCLI(t, 0, "self-update", "--tag", "v1")
	if rows, err := listRecords(dir); err != nil || len(rows) != 1 || !strings.HasPrefix(rows[0].stringValue("id"), "manual-") {
		t.Fatal(rows, err)
	}
	out, _ = invokeCLI(t, 0, "self-update", "--tag", "v2", "--id", "update")
	requireText(t, out, "Self-update update is queued for tag v2", "does not wait", "node-manager self-update-status update")
	r, err := loadRecord(dir, "update")
	if err != nil || r["tag"] != "v2" || r["phase"] != "queued" {
		t.Fatal(r, err)
	}
	r["phase"], r["outcome"], r["message"] = "done", "rolled_back", "manager unhealthy"
	r["compose_file"], r["compose_sha256"] = "/state/compose/self-update/worker.yml", strings.Repeat("a", 64)
	r["events"] = []any{Record{"at": "2026-01-01T12:00:01Z", "phase": "swapping", "note": "the helper has the swap"}}
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	invokeCLI(t, 0, "self-update", "--tag", "v2", "--id", "update")
	_, stderr := invokeCLI(t, 2, "self-update", "--tag", "v3", "--id", "update")
	requireText(t, stderr, "already used for tag v2")
	out, _ = invokeCLI(t, 0, "self-update-status", "update")
	requireText(t, out, "Self-update update: tag v2, phase done", "compose file: /state/compose/self-update/worker.yml (sha256 aaaaaaaaaaaa)", "[12:00:01] swapping: the helper has the swap", "Self-update update: rolled_back", "manager unhealthy")
}

// Read only completed records. The helper must never perform a swap here.
func TestCLIHelperResults(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	invokeCLI(t, 3, "self-update-run", "missing")
	invokeCLI(t, 2, "self-update-run", "../escape")
	dir := filepath.Join(stateDirectory(), "self-update")
	for outcome, want := range map[string]int{"succeeded": 0, "unchanged": 0, "rolled_back": 10, "failed": 11} {
		t.Run(outcome, func(t *testing.T) {
			r := newRecord(dir, "update", "v2", "")
			r["phase"], r["outcome"], r["message"] = "done", outcome, "details"
			if err := saveRecord(dir, r); err != nil {
				t.Fatal(err)
			}
			file, err := os.CreateTemp(t.TempDir(), "stdout")
			if err != nil {
				t.Fatal(err)
			}
			previous := os.Stdout
			defer func() { os.Stdout = previous; file.Close() }()
			os.Stdout = file
			invokeCLI(t, want, "self-update-run", "update")
			raw, err := os.ReadFile(file.Name())
			if err != nil {
				t.Fatal(err)
			}
			requireText(t, string(raw), fmt.Sprintf("Self-update update: %s", outcome), "details")
		})
	}
}

// Exercise startup with an already cancelled context so the loop never polls.
func daemonStartupLog(t *testing.T, login string) string {
	t.Helper()
	root := fakeDocker(t, `exit 1`)
	t.Setenv("DOCKER_CONFIG", root)
	t.Setenv("NODE_MANAGER_LOGOS_URL", "")
	t.Setenv("NODE_MANAGER_LOG_LEVEL", "info")
	if login != "" {
		if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(login), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previous)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := serveDaemon(ctx); code != 0 {
		t.Fatal(code)
	}
	return logs.String()
}

func TestCLIReportingCredentials(t *testing.T) {
	const address = "https://control.invalid"
	for _, tc := range []struct {
		name, url, key, drain string
		enabled               bool
	}{
		{"none", "", "", "", false},
		{"drain", "", "", "true", false},
		{"address", address, "", "", false},
		{"key", "", "fixture", "", false},
		{"report", address, "fixture", "", true},
		{"both", address, "fixture", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NODE_MANAGER_KIND", "worker")
			t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", tc.url)
			t.Setenv("NODE_MANAGER_NODE_KEY", tc.key)
			t.Setenv("NODE_MANAGER_DRAIN_ENABLED", tc.drain)
			logs := daemonStartupLog(t, "")
			if maintenanceEnabled() != tc.enabled || strings.Contains(logs, "reported to "+address) != tc.enabled {
				t.Fatal("wrong reporting decision")
			}
		})
	}
}
