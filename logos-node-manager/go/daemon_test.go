package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDaemonStartsOfflineAndStopsWithAnIdleQueue(t *testing.T) {
	root := fakeDocker(t, "exit 1")
	t.Setenv("NODE_MANAGER_LOGOS_URL", "")
	t.Setenv("NODE_MANAGER_NODE_KEY", "")
	t.Setenv("NODE_MANAGER_LOOP_INTERVAL_S", ".01")
	t.Setenv("DOCKER_CONFIG", root)
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"auths":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDirectory(), "deployments")
	r := newRecord(dir, "retry", "v2", "fixture")
	r["phase"] = "rolling_back"
	r["attempts"] = 2
	r["compose_file"] = filepath.Join(root, "missing.yml")
	if _, err := submitRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- serveDaemon(ctx) }()
	for ctx.Err() == nil {
		latest, err := loadRecord(dir, "retry")
		if err == nil && latest["phase"] == "done" {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Fatal(code)
	}
	assertRecord(t, dir, "retry", "failed", "rollback_failed")
	if !fileExists(filepath.Join(stateDirectory(), "heartbeat")) {
		t.Fatal("missing heartbeat")
	}
	if fileExists(filepath.Join(root, "trace")) {
		t.Fatal("missing rollback file should block Docker operations")
	}
}

func TestPruneRetainsPendingAndReferencedBundles(t *testing.T) {
	t.Setenv("NODE_MANAGER_STATE_DIR", t.TempDir())
	dir := filepath.Join(stateDirectory(), "self-update")
	var records []Record
	bundle := func(id string) string { return filepath.Join(stateDirectory(), "compose", "self-"+id, "compose.yaml") }
	for _, id := range []string{"old", "live", "previous", "unclean", "pending", "recent"} {
		r := newRecord(dir, id, "v2", "fixture")
		if id != "pending" {
			r["phase"] = "done"
		}
		r["cleaned_up"] = id != "unclean"
		r["previous_kept"] = id == "previous"
		if _, err := submitRecord(dir, r); err != nil {
			t.Fatal(err)
		}
		if err := atomicFile(bundle(id), []byte("fixture")); err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	pruneRecords(dir, records, 1, []string{bundle("live")})
	for _, r := range records {
		id := r.stringValue("id")
		want := id != "old"
		if fileExists(bundle(id)) != want || fileExists(filepath.Join(dir, id+".json")) != want {
			t.Error(id, want)
		}
	}
}

func TestFailedPrefetchIsReportedOncePerAnnouncement(t *testing.T) {
	fakeDocker(t, "exit 1")
	link := &logosLink{kind: "worker", wake: make(chan struct{}, 1)}
	announcement := map[string]any{"prefetch": map[string]any{"id": "test", "tag": "v2"}}
	link.accept(announcement)
	e := configuredEngine(false)
	if !link.prefetch(t.Context(), e) || link.download == nil || link.download.State != "failed" || link.download.Message == "" {
		t.Fatal(link.download)
	}
	link.accept(announcement)
	if link.prefetch(t.Context(), e) {
		t.Fatal("repeated announcement retried a failed download")
	}
}

func TestRepeatedDeploymentErrorsRespectPersistedAttempts(t *testing.T) {
	fakeDocker(t, "exit 1")
	t.Setenv("NODE_MANAGER_NODE_KEY", "")
	dir := filepath.Join(stateDirectory(), "deployments")
	r := newRecord(dir, "trial", "v2", "fixture")
	if _, err := submitRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 4 {
		recordError(ctx, change{dir, r}, configuredEngine(false), errors.New("fixture failure"))
	}
	assertRecord(t, dir, "trial", "failed", "internal_error")
}
