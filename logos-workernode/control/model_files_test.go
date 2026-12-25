package main

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

func TestVerifiedHubCacheUsesGitAndLFSLayout(t *testing.T) {
	config := []byte("{}")
	weights := []byte("tensor")
	git := fmt.Sprintf("%x", sha1.Sum(append([]byte("blob 2\x00"), config...)))
	lfs := fmt.Sprintf("%x", sha256.Sum256(weights))
	revision := strings.Repeat("a", 40)
	metadata := map[string]any{"sha": revision, "siblings": []any{map[string]any{"rfilename": "config.json", "blobId": git, "size": len(config)}, map[string]any{"rfilename": "layers/model.safetensors", "lfs": map[string]string{"sha256": lfs}, "size": len(weights)}, map[string]any{"rfilename": "original/unused.bin"}}}
	route := http.NewServeMux()
	route.HandleFunc("/api/models/a/b", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(metadata) })
	route.HandleFunc("/a/b/resolve/"+revision+"/config.json", func(w http.ResponseWriter, r *http.Request) { w.Write(config) })
	route.HandleFunc("/a/b/resolve/"+revision+"/layers/model.safetensors", func(w http.ResponseWriter, r *http.Request) { w.Write(weights) })
	srv := httptest.NewServer(route)
	defer srv.Close()
	ctx := t.Context()
	dir := t.TempDir()
	inv, err := hubInventory(ctx, srv.URL, "a/b")
	if err != nil || len(inv.files) != 2 || inv.size != 8 {
		t.Fatal(inv, err)
	}
	if err = persistModel(ctx, srv.URL, dir, "a/b", inv); err != nil {
		t.Fatal(err)
	}
	snap := existingSnapshot(dir, "a/b")
	got, err := os.ReadFile(filepath.Join(snap, "layers", "model.safetensors"))
	if err != nil || string(got) != "tensor" {
		t.Fatal(string(got), err)
	}
	if _, err := os.Stat(filepath.Join(cacheModelDir(dir, "a/b"), "blobs", lfs)); err != nil {
		t.Fatal(err)
	}
	cmd := lane.Launch{Args: []string{"--revision=main", "--tokenizer", "{model_path}/config.json"}, Env: map[string]string{"HF_HUB_CACHE": dir, "HF_HUB_OFFLINE": "1"}}
	if err := expandModelPath(ctx, lane.Config{Model: "a/b"}, &cmd); err != nil || cmd.Args[2] != filepath.Join(snap, "config.json") {
		t.Fatal(cmd, err)
	}
	cmd.Args = []string{"--revision", "../other", "{model_path}/config.json"}
	if err := expandModelPath(ctx, lane.Config{Model: "a/b"}, &cmd); err == nil {
		t.Fatal("nonlocal revision accepted")
	}
	cmd.Args = []string{"--revision", "main", "{model_path}/missing.json"}
	if err := expandModelPath(ctx, lane.Config{Model: "a/b"}, &cmd); err == nil || !strings.Contains(err.Error(), "offline") {
		t.Fatal(err)
	}
	inv.files[0].hash = strings.Repeat("0", 40)
	fresh := t.TempDir()
	if err = persistModel(ctx, srv.URL, fresh, "a/b", inv); err == nil || existingSnapshot(fresh, "a/b") != "" {
		t.Fatal("corrupt snapshot became visible")
	}
	metadata["siblings"] = []any{map[string]any{"rfilename": "../secret", "blobId": git, "size": 2}}
	if _, err = hubInventory(ctx, srv.URL, "a/b"); err == nil {
		t.Fatal("unexpected file path accepted")
	}
}

func TestShardedCheckpointReadyRejectedAndSpeculative(t *testing.T) {
	c := settings.Defaults()
	dir := t.TempDir()
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", dir)
	c.Engines.VLLM.ConvertOnSpawn = false
	e := newLaneEngine(c)
	e.version = "1.0"
	l, err := lane.Decode(map[string]any{"model": "a/b", "vllm_config": map[string]any{"tensor_parallel_size": 2}})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, ".sharded_cache", "a__b", "tp2")
	if path, err := e.prepareShards(t.Context(), l, false); err != nil || path != "" {
		t.Fatal(path, err)
	}
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, shardMarker), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if path, err := e.prepareShards(t.Context(), l, false); err != nil || path != target {
		t.Fatal(path, err)
	}
	l.Engine.Speculative = "{}"
	if path, err := e.prepareShards(t.Context(), l, true); err != nil || path != "" {
		t.Fatal(path, err)
	}
	l.Engine.Speculative = ""
	e.rejectShards(target)
	if path, err := e.prepareShards(t.Context(), l, true); err != nil || path != "" {
		t.Fatal(path, err)
	}
}
