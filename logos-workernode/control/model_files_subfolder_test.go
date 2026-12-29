package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/worker/settings"
)

func TestModelFilesPrefetchKeepsRootCheckpointsAndSharesBlobs(t *testing.T) {
	const repo = "owner/standard"
	commit := strings.Repeat("a", 40)
	blob := sha256.Sum256([]byte("{}"))
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/api/models/owner/standard/revision/release/v1":
			fmt.Fprintf(w, `{"sha":"%s","siblings":[
				{"rfilename":"config.json","size":2,"lfs":{"sha256":"%x"}},
				{"rfilename":"encoder/config.json","size":2,"lfs":{"sha256":"%x"}}
			]}`, commit, blob, blob)
		case "/owner/standard/resolve/" + commit + "/config.json":
			fmt.Fprint(w, "{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	// Enough space above the reserve to download the common blob once.
	disk := snapshotDisk
	t.Cleanup(func() { snapshotDisk = disk })
	snapshotDisk = func(string) map[string]any {
		return map[string]any{"total_mb": 10000, "free_mb": 1024 + 2.0/mib}
	}
	env := map[string]string{"HF_HOME": t.TempDir(), "HF_ENDPOINT": server.URL}
	hub := filepath.Join(env["HF_HOME"], "hub")
	source := modelSource{revision: "release/v1"}
	for range 2 {
		if err := prefetchModel(t.Context(), repo, source, env); err != nil {
			t.Fatal(err)
		}
	}
	snap := cachedRevision(hub, repo, source.revision)
	if snap != filepath.Join(cacheModelDir(hub, repo), "snapshots", commit) || existingSnapshot(hub, repo) != "" {
		t.Fatal("wrong cached revision", snap)
	}
	for _, name := range []string{"config.json", "encoder/config.json"} {
		if data, err := os.ReadFile(filepath.Join(snap, name)); err != nil || string(data) != "{}" {
			t.Fatal(name, string(data), err)
		}
	}
	if requests.Load() != 2 {
		t.Fatal("expected one inventory and one shared blob", requests.Load())
	}
	if err := prefetchModel(t.Context(), repo, modelSource{revision: "absent"}, env); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatal("missing branch did not surface Hub error", err)
	}
	env["HF_HUB_OFFLINE"] = "ON"
	if err := prefetchModel(t.Context(), repo, modelSource{subfolder: "bf16"}, env); err != nil || requests.Load() != 3 {
		t.Fatal("offline prefetch contacted the Hub", err)
	}
}

func TestModelFilesInvalidRevisionsCannotReplaceCachedRefs(t *testing.T) {
	hub := t.TempDir()
	env := map[string]string{"HF_HUB_CACHE": hub, "HF_ENDPOINT": "invalid:"}
	for _, rev := range []string{".", "../main", "tags/../main", "/main"} {
		if err := prefetchModel(t.Context(), fixtureRepo, modelSource{revision: rev}, env); err == nil || !strings.Contains(err.Error(), "invalid model revision") {
			t.Fatal(rev, err)
		}
		if err := persistRevision(t.Context(), "", hub, fixtureRepo, rev, "", modelSnapshot{}); err == nil || cachedRevision(hub, fixtureRepo, rev) != "" {
			t.Fatal("accepted invalid revision", rev)
		}
	}
	ref := filepath.Join(cacheModelDir(hub, fixtureRepo), "refs", "release")
	if err := writeSnapshotFile(ref, []byte("prior")); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshotFile(filepath.Join(ref, "v2"), []byte("next")); err == nil {
		t.Fatal("accepted a ref nested under an existing file")
	}
	if value, err := os.ReadFile(ref); err != nil || string(value) != "prior" {
		t.Fatal("existing ref changed", string(value), err)
	}
}

func TestModelFilesMalformedSelectorDoesNotPrefetchWholeRepoOrBlockQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/models/owner/next" {
			t.Errorf("unexpected Hub request %q", r.URL.Path)
		} else {
			cancel()
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	t.Setenv("HF_ENDPOINT", server.URL)
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	t.Setenv("HF_TOKEN", "")
	cfg := settings.Defaults()
	cfg.Entries = []settings.ModelEntry{{Name: fixtureRepo, Overrides: map[string]any{"extra_args": "--hf-subfolder bf16"}}}
	e := newLaneEngine(cfg)
	e.enqueueModelsLocked([]string{fixtureRepo, "owner/next"})
	e.enqueueModelsLocked([]string{fixtureRepo})
	t.Setenv("HF_HUB_OFFLINE", "yes")
	e.prefetch(ctx)
	if len(e.modelQueue) != 2 {
		t.Fatal("offline prefetch should preserve one job per model", e.modelQueue)
	}
	t.Setenv("HF_HUB_OFFLINE", "0")
	e.prefetch(ctx)
	if ctx.Err() != context.Canceled || len(e.modelQueue) != 0 || e.fetchingModel != "" {
		t.Fatal("next model was not processed", ctx.Err(), e.modelQueue, e.fetchingModel)
	}
}
