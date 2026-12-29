package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// A model that redirects Hub requests to a different endpoint must
// supply its own token. Never forward the worker's default credential.
func hubEnvironment(overrides any) map[string]string {
	env := map[string]string{}
	for _, key := range []string{"HF_ENDPOINT", "HF_TOKEN", "HF_HOME", "HF_HUB_CACHE", "HF_HUB_OFFLINE"} {
		var value string
		var ok bool
		switch values := overrides.(type) {
		case map[string]string:
			value, ok = values[key]
		case map[string]any:
			value, ok = values[key].(string)
		}
		if ok {
			env[key] = value
		} else if key != "HF_TOKEN" {
			env[key] = os.Getenv(key)
		}
	}
	if _, explicit := env["HF_TOKEN"]; !explicit && env["HF_ENDPOINT"] == os.Getenv("HF_ENDPOINT") {
		env["HF_TOKEN"] = os.Getenv("HF_TOKEN")
	}
	return env
}

func (e *laneEngine) snapshotEnvLocked(overrides any) map[string]string {
	root := cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), e.cfg.Worker.Cache, e.cfg.Worker.Models)
	env := hubEnvironment(overrides)
	env["HF_HOME"] = cmp.Or(env["HF_HOME"], filepath.Join(root, ".hf_cache"))
	return env
}

func subfolderManifest(dir, hash, folder string) string {
	return filepath.Join(dir, ".logos-subfolders", hash, digest(folder)+".json")
}

// A Hub snapshot may contain just config.json, or one shard of a checkpoint.
// Record the complete inventory outside the snapshot after all downloads
// succeed, so an offline launch can check every file without calling the Hub.
func writeSubfolderManifest(dir, hash, folder string, files map[string]int64) error {
	data, err := json.Marshal(files)
	if err != nil {
		return err
	}
	return writeSnapshotFile(subfolderManifest(dir, hash, folder), data)
}

func checkpointFiles(files map[string]int64) bool {
	if files["config.json"] <= 0 {
		return false
	}
	for name, size := range files {
		switch filepath.Ext(name) {
		case ".safetensors", ".bin", ".pt", ".pth", ".gguf":
			if size > 0 {
				return true
			}
		}
	}
	return false
}

func cachedSubfolder(hub, model string, source modelSource) string {
	if source.validate() != nil || !validSubfolder(source.subfolder) {
		return ""
	}
	snap := cachedRevision(hub, model, cmp.Or(source.revision, "main"))
	if snap == "" {
		return ""
	}
	dir, hash := cacheModelDir(hub, model), filepath.Base(snap)
	data, err := os.ReadFile(subfolderManifest(dir, hash, source.subfolder))
	var files map[string]int64
	if err != nil || json.Unmarshal(data, &files) != nil || !checkpointFiles(files) {
		return ""
	}
	// The relative symlinks in a Hub snapshot may point into the repository's
	// blobs directory, but never outside that repository.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer root.Close()
	for name, size := range files {
		if !filepath.IsLocal(name) || filepath.Clean(name) != name {
			return ""
		}
		st, err := root.Stat(filepath.Join("snapshots", hash, source.subfolder, name))
		if err != nil || !st.Mode().IsRegular() || st.Size() != size {
			return ""
		}
	}
	path, err := filepath.Abs(filepath.Join(snap, source.subfolder))
	if err != nil {
		return ""
	}
	return path
}

// Prefetch and lane startup can arrive at the same time. Only one of them
// should download the weights and consume the disk allowance for this repo.
var snapshotDownloads sync.Map

func ensureSubfolder(ctx context.Context, model string, source modelSource, env map[string]string) (string, error) {
	if err := source.validate(); err != nil {
		return "", err
	}
	if _, err := modelHubPath(model); err != nil {
		return "", err
	}
	revision := cmp.Or(source.revision, "main")
	if !validSubfolder(source.subfolder) || !validRevision(revision) {
		return "", errors.New("invalid model subfolder or revision")
	}
	hub, err := filepath.Abs(cmp.Or(env["HF_HUB_CACHE"], filepath.Join(env["HF_HOME"], "hub")))
	if err != nil {
		return "", err
	}
	dir := cacheModelDir(hub, model)
	for {
		if path := cachedSubfolder(hub, model, source); path != "" {
			return path, nil
		}
		if hubOffline(env["HF_HUB_OFFLINE"]) {
			return "", fmt.Errorf("checkpoint %q is incomplete while the model hub is offline", source.subfolder)
		}
		done := make(chan struct{})
		pending, busy := snapshotDownloads.LoadOrStore(dir, done)
		if !busy {
			defer close(done)
			defer snapshotDownloads.Delete(dir)
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-pending.(chan struct{}):
		}
	}
	endpoint := cmp.Or(env["HF_ENDPOINT"], "https://huggingface.co")
	inv, err := hubRevisionFiles(ctx, endpoint, model, revision, env["HF_TOKEN"], source.subfolder)
	if err != nil {
		return "", err
	}
	files := make(map[string]int64, len(inv.files))
	for _, f := range inv.files {
		files[strings.TrimPrefix(f.name, source.subfolder+"/")] = f.bytes
	}
	if !checkpointFiles(files) {
		return "", fmt.Errorf("checkpoint directory %q requires config.json and model weights", source.subfolder)
	}
	if err := downloadSnapshot(ctx, endpoint, hub, model, revision, env["HF_TOKEN"], inv); err != nil {
		return "", err
	}
	if err := writeSubfolderManifest(dir, inv.hash, source.subfolder, files); err != nil {
		return "", err
	}
	if path := cachedSubfolder(hub, model, source); path != "" {
		return path, nil
	}
	return "", fmt.Errorf("checkpoint directory %q is incomplete", source.subfolder)
}
