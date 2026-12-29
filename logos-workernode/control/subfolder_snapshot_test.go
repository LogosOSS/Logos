package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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

const fixtureRepo = "owner/variants"

func variantHub(t *testing.T, revision string) (map[string]string, *atomic.Int32) {
	t.Helper()
	disk := snapshotDisk
	snapshotDisk = func(string) map[string]any {
		return map[string]any{"total_mb": 10000, "free_mb": 1025}
	}
	t.Cleanup(func() { snapshotDisk = disk })
	files := map[string]string{
		"formats/bf16/config.json":            "{}",
		"formats/bf16/shards/one.safetensors": "tensor",
		"formats/bf16/shards/two.safetensors": "other",
		"formats/bf16/tokenizer.json":         "{ }",
	}
	siblings := []any{}
	for name, content := range files {
		siblings = append(siblings, map[string]any{
			"rfilename": name, "size": len(content),
			"lfs": map[string]string{"sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(content)))},
		})
	}
	for _, name := range []string{"formats/bf16-old/config.json", "formats/fp8/model.safetensors", "root.gguf"} {
		siblings = append(siblings, map[string]any{"rfilename": name, "size": 1 << 40, "blobId": revision})
	}
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture" {
			t.Error("missing Hub token")
		}
		if strings.HasPrefix(r.URL.Path, "/api/models/"+fixtureRepo) {
			_ = json.NewEncoder(w).Encode(map[string]any{"sha": revision, "siblings": siblings})
			return
		}
		downloads.Add(1)
		name := strings.TrimPrefix(r.URL.Path, "/"+fixtureRepo+"/resolve/"+revision+"/")
		content, ok := files[name]
		if !ok {
			t.Errorf("unexpected download %q", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, content)
	}))
	t.Cleanup(server.Close)
	return map[string]string{"HF_ENDPOINT": server.URL, "HF_HUB_CACHE": t.TempDir(), "HF_TOKEN": "fixture", "HF_HUB_OFFLINE": "0"}, &downloads
}

func TestSubfolderPrefetchUsesModelPlanAndRepairsIncompleteCache(t *testing.T) {
	t.Setenv("HF_HUB_OFFLINE", "0")
	revision := strings.Repeat("a", 40)
	env, downloads := variantHub(t, revision)
	args := []string{"--revision=" + revision, "--hf-subfolder", "formats/bf16"}
	cfg := settings.Defaults()
	// Central configuration arrives as JSON objects, unlike a decoded lane's string map.
	overrides := map[string]any{}
	for k, v := range env {
		overrides[k] = v
	}
	cfg.Entries = []settings.ModelEntry{{Name: fixtureRepo, Overrides: map[string]any{"extra_args": args, "env_overrides": overrides}}}
	e := newLaneEngine(cfg)
	e.enqueueModelsLocked([]string{fixtureRepo})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.prefetch(ctx)
	}()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.mu.Lock()
		idle := len(e.modelQueue) == 0 && e.fetchingModel == ""
		e.mu.Unlock()
		if idle {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("prefetch did not finish")
		}
		time.Sleep(time.Millisecond)
	}

	source := parseModelSource(args)
	dir := cacheModelDir(env["HF_HUB_CACHE"], fixtureRepo)
	want := filepath.Join(dir, "snapshots", revision, "formats", "bf16")
	env["HF_HUB_OFFLINE"] = "YES"
	path, err := ensureSubfolder(ctx, fixtureRepo, source, env)
	if err != nil || path != want || downloads.Load() != 4 {
		t.Fatal(path, err, downloads.Load())
	}
	if err = os.Remove(filepath.Join(dir, "blobs", fmt.Sprintf("%x", sha256.Sum256([]byte("other"))))); err != nil {
		t.Fatal(err)
	}
	if _, err = ensureSubfolder(ctx, fixtureRepo, source, env); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatal("accepted a partial offline checkpoint", err)
	}
	env["HF_HUB_OFFLINE"] = "0"
	if path, err = ensureSubfolder(ctx, fixtureRepo, source, env); err != nil || path != want || downloads.Load() != 5 {
		t.Fatal(path, err, downloads.Load())
	}
}

func TestSubfolderRejectsUnselectedVariantsUnreviewedRevisionsAndLowDisk(t *testing.T) {
	env, downloads := variantHub(t, strings.Repeat("a", 40))
	ctx := t.Context()
	if err := prefetchModel(ctx, fixtureRepo, modelSource{}, env); err == nil || !strings.Contains(err.Error(), "--hf-subfolder") {
		t.Fatal("whole-repo prefetch allowed", err)
	}
	pin := strings.Repeat("b", 40)
	source := modelSource{subfolder: "formats/bf16", revision: pin, codeRevision: pin, trust: true}
	if _, err := ensureSubfolder(ctx, fixtureRepo, source, env); err == nil || !strings.Contains(err.Error(), "pinned") {
		t.Fatal("accepted a different commit", err)
	}
	for _, folder := range []string{"formats/fp8", "formats/bf16-old", "../other", "formats/bf"} {
		if _, err := ensureSubfolder(ctx, fixtureRepo, modelSource{subfolder: folder}, env); err == nil {
			t.Fatalf("accepted missing, invalid or incomplete folder %q", folder)
		}
	}
	snapshotDisk = func(string) map[string]any {
		return map[string]any{"total_mb": 10000, "free_mb": 1024}
	}
	if _, err := ensureSubfolder(ctx, fixtureRepo, modelSource{subfolder: "formats/bf16"}, env); err == nil || !strings.Contains(err.Error(), "disk") {
		t.Fatal("ignored disk reserve", err)
	}
	if downloads.Load() != 0 {
		t.Fatal("downloaded before checking checkpoint and disk")
	}
}

func TestSubfolderRequiresValidSourceEvenWhenCached(t *testing.T) {
	pin := strings.Repeat("a", 40)
	env, downloads := variantHub(t, pin)
	const folder = "formats/bf16"
	if _, err := ensureSubfolder(t.Context(), fixtureRepo, modelSource{subfolder: folder}, env); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		model  string
		source modelSource
	}{
		{fixtureRepo, modelSource{subfolder: folder, revision: pin, trust: true}},
		{fixtureRepo, modelSource{subfolder: folder, revision: "../main"}},
		{fixtureRepo, parseModelSource([]string{"--hf-subfolder=" + folder, "--hf-subfolder=" + folder})},
		{"owner/repo/other", modelSource{subfolder: folder}},
	} {
		if cachedSubfolder(env["HF_HUB_CACHE"], tc.model, tc.source) != "" {
			t.Errorf("returned cached path for invalid source %q %+v", tc.model, tc.source)
		}
		if _, err := ensureSubfolder(t.Context(), tc.model, tc.source, env); err == nil {
			t.Errorf("accepted invalid source %q %+v", tc.model, tc.source)
		}
	}
	if downloads.Load() != 4 {
		t.Fatal("invalid source triggered a download")
	}
}

func TestSubfolderRejectsCorruptInventoryAndExternalLinks(t *testing.T) {
	pin := strings.Repeat("a", 40)
	env, _ := variantHub(t, pin)
	source := modelSource{subfolder: "formats/bf16"}
	path, err := ensureSubfolder(t.Context(), fixtureRepo, source, env)
	if err != nil {
		t.Fatal(err)
	}
	hub := env["HF_HUB_CACHE"]
	manifest := subfolderManifest(cacheModelDir(hub, fixtureRepo), pin, source.subfolder)
	for _, data := range []string{
		`{"config.json":`,
		`{"config.json":2,"shards/one.safetensors":0}`,
		`{"config.json":2,"shards/one.safetensors":6,"shards/../tokenizer.json":3}`,
		`{"config.json":2,"shards/one.safetensors":7}`,
	} {
		if err := os.WriteFile(manifest, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if cachedSubfolder(hub, fixtureRepo, source) != "" {
			t.Errorf("accepted corrupt inventory %s", data)
		}
	}
	// A file of the right size is insufficient when the link leaves the repo.
	outside := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(outside, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(path, "config.json")
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, config); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureSubfolder(t.Context(), fixtureRepo, source, env); err == nil {
		t.Fatal("returned a checkpoint with an external config link after repairing the inventory")
	}
}

func TestSubfolderRetriesIncompleteManifestWithoutDownloadingAgain(t *testing.T) {
	env, downloads := variantHub(t, strings.Repeat("a", 40))
	source := modelSource{subfolder: "formats/bf16"}
	dir := cacheModelDir(env["HF_HUB_CACHE"], fixtureRepo)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(dir, ".logos-subfolders")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureSubfolder(t.Context(), fixtureRepo, source, env); err == nil || downloads.Load() != 4 {
		t.Fatal("failed manifest write did not prevent launch", err, downloads.Load())
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureSubfolder(t.Context(), fixtureRepo, source, env); err != nil || downloads.Load() != 4 {
		t.Fatal("retry should reuse the downloaded files", err, downloads.Load())
	}
}

func TestSubfolderWaiterCancellationKeepsPrefetchOwnership(t *testing.T) {
	env, downloads := variantHub(t, strings.Repeat("a", 40))
	dir := cacheModelDir(env["HF_HUB_CACHE"], fixtureRepo)
	pending := make(chan struct{})
	snapshotDownloads.Store(dir, pending)
	defer snapshotDownloads.Delete(dir)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ensureSubfolder(ctx, fixtureRepo, modelSource{subfolder: "formats/bf16"}, env); err != context.Canceled {
		t.Fatal(err)
	}
	if owner, ok := snapshotDownloads.Load(dir); !ok || owner != pending || downloads.Load() > 0 {
		t.Fatal("cancelled lane interrupted prefetch")
	}
}
