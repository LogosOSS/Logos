package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

// Fail JSON encoding after verification, leaving the last saved phase on disk.
// A restart can still reject the new containers and need the previous bundle.
func interruptFinalSave(t *testing.T, e engine, c change) change {
	t.Helper()
	if err := e.prepare(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	for _, phase := range []string{"queued", "pulling", "draining", "swapping"} {
		if c.Record["phase"] != phase {
			t.Fatalf("expected %s, got %v", phase, c.Record["phase"])
		}
		if err := e.deployPhase(t.Context(), c); err != nil {
			t.Fatal(err)
		}
	}
	c.Record["invalid"] = make(chan int)
	if err := c.finish("succeeded", "", "ready"); err == nil {
		t.Fatal("expected a failed final save")
	}
	r, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil || r["phase"] != "verifying" {
		t.Fatal("wrong recovery point", err)
	}
	if err := e.publishPendingBundle(c.directory); err != nil {
		t.Fatal(err)
	}
	return change{c.directory, r}
}

func TestWorkerRollbackAfterInterruptedFinalSave(t *testing.T) {
	f := newWorkerFixture(t)
	f.bundled(t, true)
	f.put(t, lastWorkerBundle, "last-good\n")
	c := interruptFinalSave(t, f.engine, workerOrder("resume", "v2"))
	t.Setenv("REJECT", "true")
	f.run(t, c, "rolled_back")
	f.check(t, "running", "old")
	f.check(t, "started", "release\nlast-good")
	f.check(t, lastWorkerBundle, "last-good")
}

func TestCoreRollbackAfterInterruptedFinalSave(t *testing.T) {
	root, e, c := coreDeployment(t, "verify-failed")
	previous := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	candidate := filepath.Join(stateDirectory(), "compose", "next", e.bundleName())
	if err := atomicFile(previous, []byte("last-good")); err != nil {
		t.Fatal(err)
	}
	if err := atomicFile(candidate, []byte("release")); err != nil {
		t.Fatal(err)
	}
	c.Record["compose_file"], c.Record["compose_settled"] = candidate, true
	c = interruptFinalSave(t, e, c)
	if err := configuredEngine(false).deploy(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if c.Record["outcome"] != "rolled_back" || !strings.Contains(readTrace(t, root), "-f "+previous+" --env-file "+e.envFile+" up ") {
		t.Fatal("did not roll back using the saved bundle")
	}
	if got, err := os.ReadFile(previous); err != nil || string(got) != "last-good" {
		t.Fatalf("rollback used %q, want last-good: %v", got, err)
	}
}

func TestDaemonRecoversCommittedCompose(t *testing.T) {
	for _, kind := range []string{"worker", "core"} {
		for _, source := range []string{"bundle", "host"} {
			t.Run(kind+"/"+source, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					recoverCommittedCompose(t, kind, source)
				})
			})
		}
	}
}

func TestBundlePublicationRequiresMatchingSuccess(t *testing.T) {
	for _, state := range []string{"pruned", "reused", "failed", "rolled_back"} {
		t.Run(state, func(t *testing.T) {
			f := newWorkerFixture(t)
			f.put(t, lastWorkerBundle, "last-good")
			c := workerOrder("resume", "v2")
			if err := f.engine.stageBundlePublication(c); err != nil {
				t.Fatal(err)
			}
			if state != "pruned" {
				c.Record["phase"], c.Record["outcome"] = "done", state
				if state == "reused" {
					c.Record["requested_at"], c.Record["outcome"] = "2030-01-01T00:00:00Z", "succeeded"
				}
				if err := c.save(); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.engine.publishPendingBundle(c.directory); err != nil {
				t.Fatal(err)
			}
			f.check(t, lastWorkerBundle, "last-good")
			if fileExists(f.engine.bundleMarker(c.directory)) {
				t.Fatal("retained a stale marker")
			}
		})
	}
}

func TestDaemonBlocksNextDeploymentUntilComposeIsPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := offlineDaemon(t)
		c := workerOrder("first", "v2")
		c.Record["compose_file"] = filepath.Join(f.root, "unavailable")
		if err := c.finish("succeeded", "", "ready"); !os.IsNotExist(err) {
			t.Fatal("expected a missing source file", err)
		}
		next := workerOrder("second", "v3")
		if err := next.save(); err != nil {
			t.Fatal(err)
		}
		stop := startDaemonLoop(t)
		stop()
		if r, err := loadRecord(c.directory, "second"); err != nil || r["phase"] != "queued" || f.read(t, "trace") != "" {
			t.Fatal("started a deployment with a stale rollback file", err)
		}
	})
}

func recoverCommittedCompose(t *testing.T, kind, source string) {
	t.Helper()
	f := offlineDaemon(t)
	t.Setenv("NODE_MANAGER_KIND", kind)
	e := configuredEngine(false)
	c := workerOrder("next", "v2")
	current := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	// Block both replacement and removal after the terminal record is visible.
	if err := atomicFile(filepath.Join(current, "blocked"), nil); err != nil {
		t.Fatal(err)
	}
	if source == "bundle" {
		candidate := filepath.Join(stateDirectory(), "compose", "next", e.bundleName())
		if err := atomicFile(candidate, []byte("release")); err != nil {
			t.Fatal(err)
		}
		c.Record["compose_file"] = candidate
	}
	if err := c.finish("unchanged", "", "ready"); err == nil {
		t.Error("expected publication failure")
	}
	r, err := loadRecord(c.directory, "next")
	if err != nil || r["phase"] != "done" || r["outcome"] != "unchanged" {
		t.Fatal("lost the terminal record", err)
	}
	if err := os.Rename(current, current+".blocked"); err != nil {
		t.Fatal(err)
	}
	if err := atomicFile(current, []byte("last-good")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		stop := startDaemonLoop(t)
		stop()
		got, err := os.ReadFile(current)
		if source == "bundle" && (err != nil || string(got) != "release") {
			t.Fatalf("bundle after restart: %q, %v", got, err)
		}
		if source == "host" && !os.IsNotExist(err) {
			t.Fatalf("retained bundle after switching to the host file: %q, %v", got, err)
		}
	}
	if strings.Contains(f.read(t, "trace"), " up ") {
		t.Fatal("repeated a completed deployment")
	}
}

func TestCommittedBundleRecoversAutomaticUpdate(t *testing.T) {
	f := newWorkerFixture(t)
	f.put(t, ".env", "NODE_MANAGER_SELF_UPDATE=true\n")
	f.put(t, lastWorkerBundle, "last-good")
	c := workerOrder("order", "v2")
	c.Record["compose_file"] = filepath.Join(f.root, "bundle")
	if err := f.engine.stageBundlePublication(c); err != nil {
		t.Fatal(err)
	}
	c.Record["phase"], c.Record["outcome"] = "done", "succeeded"
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	// The process died after committing the outcome, before its follow-up work.
	for range 2 {
		if err := f.engine.publishPendingBundle(c.directory); err != nil {
			t.Fatal(err)
		}
	}
	updates, err := listRecords(filepath.Join(stateDirectory(), "self-update"))
	if err != nil || len(updates) != 1 || updates[0]["id"] != "order" || updates[0]["tag"] != "v2" || updates[0]["phase"] != "queued" {
		t.Fatal("missing or duplicate automatic update after marker recovery", err)
	}
}

func TestStorageFailureDoesNotSpendVerificationRetries(t *testing.T) {
	f := newWorkerFixture(t)
	f.put(t, lastWorkerBundle, "last-good")
	c := workerOrder("order", "v2")
	c.Record["phase"] = "verifying"
	c.Record["compose_file"] = filepath.Join(f.root, "bundle")
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	// Only the marker write fails. The order itself remains writable.
	if err := os.Mkdir(f.engine.bundleMarker(c.directory), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 3 {
		err := c.finish("succeeded", "", "ready")
		if err == nil {
			t.Fatal("expected a marker error")
		}
		recordError(ctx, c, f.engine, err)
		c.Record = savedDrain(t, c)
		if c.attempts() != 0 || c.Record["phase"] != "verifying" {
			t.Fatal("storage failure counted as a verification failure")
		}
	}
	f.check(t, lastWorkerBundle, "last-good")
}
