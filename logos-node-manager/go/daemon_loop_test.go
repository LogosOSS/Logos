package main

import (
	"context"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func offlineDaemon(t *testing.T) workerFixture {
	t.Helper()
	f := newWorkerFixture(t)
	t.Setenv("DOCKER_CONFIG", f.root)
	t.Setenv("NODE_MANAGER_LOGOS_URL", "")
	t.Setenv("NODE_MANAGER_LOOP_INTERVAL_S", "1")
	return f
}

// Wait for the loop to block on a timer before inspecting the on-disk state.
func startDaemonLoop(t *testing.T) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() { done <- serveDaemon(ctx) }()
	synctest.Wait()
	return func() {
		cancel()
		if code := <-done; code != 0 {
			t.Errorf("daemon returned %d", code)
		}
		synctest.Wait()
	}
}

func TestDaemonContinuesAfterRepeatedErrors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		first := workerOrder("first", "v2")
		first.Record["requested_at"] = "2026-01-01"
		first.Record["phase"] = "pulling"
		first.Record["compose_settled"] = true
		first.Record["compose_file"] = filepath.Join(f.root, "missing.yml")
		second := workerOrder("second", "v3")
		second.Record["requested_at"] = "2026-01-02"
		for _, c := range []change{second, first} {
			if err := c.save(); err != nil {
				t.Fatal(err)
			}
		}
		f.put(t, "state/deployments/run 1.json", "{}")
		f.put(t, "state/deployments/broken.json", "{")
		f.put(t, "state/self-update", "unreadable directory")
		stop := startDaemonLoop(t)
		defer stop()
		if !heartbeatFresh(stateDirectory(), 5) {
			t.Fatal("missing initial heartbeat")
		}
		f.check(t, "running", "old")
		if strings.Contains(f.read(t, "trace"), " up ") {
			t.Fatal("deployment overtook first order")
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assertRecord(t, first.directory, "first", "failed", "internal_error")
		r, err := loadRecord(first.directory, "first")
		if err != nil || r["attempts"] != float64(3) || !strings.Contains(r.stringValue("message"), "missing.yml") {
			t.Fatal(r, err)
		}
		assertRecord(t, second.directory, "second", "succeeded", "")
		if strings.Contains(f.read(t, "trace"), "worker|v2") {
			t.Fatal("failed order changed the worker")
		}
		third := workerOrder("third", "v4")
		if err := third.save(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		assertRecord(t, third.directory, "third", "unchanged", "")
	})
}

func TestDaemonResumesVerificationAfterStop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", "30")
		c := workerOrder("trial", "v2")
		if err := c.save(); err != nil {
			t.Fatal(err)
		}
		stop := startDaemonLoop(t)
		stop()
		r, err := loadRecord(c.directory, "trial")
		if err != nil || r["phase"] != "verifying" || r["attempts"] != float64(0) || r["outcome"] != nil {
			t.Fatal(r, err)
		}
		t.Setenv("NODE_MANAGER_STABILITY_WINDOW_S", "0")
		stop = startDaemonLoop(t)
		stop()
		assertRecord(t, c.directory, "trial", "succeeded", "")
		if calls := strings.Count(f.read(t, "trace"), " up "); calls != 1 {
			t.Fatalf("started the worker %d times", calls)
		}
	})
}

func TestDaemonWaitsForHelperBeforeDeploying(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		app := workerOrder("shared", "v2")
		if err := app.save(); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(stateDirectory(), "self-update")
		helper := newRecord(dir, "shared", "v1", "test")
		helper["phase"], helper["handed_over_at"] = "handed_over", utcNow()
		if err := saveRecord(dir, helper); err != nil {
			t.Fatal(err)
		}
		previous := dockerCommand
		t.Cleanup(func() { dockerCommand = previous })
		var checks atomic.Int32
		dockerCommand = func(args ...string) *exec.Cmd {
			if args[0] == "inspect" && args[len(args)-1] == helperName {
				checks.Add(1)
				return exec.Command("/bin/sh", "-c", `echo '[{"Id":"helper","State":{"Running":true}}]'`)
			}
			return previous(args...)
		}
		stop := startDaemonLoop(t)
		defer stop()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if checks.Load() < 3 || f.read(t, "trace") != "" {
			t.Fatalf("helper checks %d, commands %s", checks.Load(), f.read(t, "trace"))
		}
		helper["phase"], helper["outcome"], helper["cleaned_up"] = "done", "succeeded", true
		if err := saveRecord(dir, helper); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		assertRecord(t, app.directory, "shared", "succeeded", "")
		if r, err := loadRecord(dir, "shared"); err != nil || r["tag"] != "v1" {
			t.Fatal("overwrote helper", r, err)
		}
	})
}

func TestDaemonRetriesReportsWithoutBlockingDeployment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		offlineDaemon(t)
		t.Setenv("NODE_MANAGER_NODE_KEY", "fixture-key")
		t.Setenv("NODE_MANAGER_ORCHESTRATOR_URL", "https://control.invalid")
		previous := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = previous })
		var attempts atomic.Int32
		http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			if !strings.HasSuffix(req.URL.Path, "/report") {
				t.Errorf("unexpected maintenance call %q", req.URL.Path)
			}
			if attempts.Add(1) == 1 {
				return reportReply(503, "{}")
			}
			return reportReply(200, "{}")
		})
		first := workerOrder("first", "v2")
		failDeployment(t, first)
		second := workerOrder("second", "v3")
		second.Record["from_logos"] = true
		if err := second.save(); err != nil {
			t.Fatal(err)
		}
		stop := startDaemonLoop(t)
		defer stop()
		assertRecord(t, second.directory, "second", "succeeded", "")
		if attempts.Load() != 1 {
			t.Fatalf("initial reports %d", attempts.Load())
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		r, err := loadRecord(first.directory, "first")
		if err != nil || attempts.Load() != 2 || r["reported_at"] == nil {
			t.Fatalf("reports %d, state %v, %v", attempts.Load(), r, err)
		}
	})
}
