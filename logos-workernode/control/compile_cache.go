package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"logos.local/worker/lane"
)

var torchCUDA = regexp.MustCompile(`(?m)^cuda(?:\s*:[^=]+)?\s*=\s*['"]([0-9.]+)['"]`)

func packageVersion(pkg string) (string, string) {
	for _, root := range []string{os.Getenv("VIRTUAL_ENV"), "/opt/venv", "/usr/local", "/usr"} {
		if root == "" {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(root, "lib", "python*", "site-packages", pkg+"-*.dist-info", "METADATA"))
		for _, p := range files {
			b, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			for line := range strings.SplitSeq(string(b), "\n") {
				if line == "" {
					break
				}
				if v, ok := strings.CutPrefix(line, "Version: "); ok {
					return strings.TrimSpace(v), filepath.Dir(filepath.Dir(p))
				}
			}
		}
	}
	return "unknown", ""
}

func cacheMetadata(c lane.Config, root string, versions map[string]string) (string, map[string]string) {
	if root == "" || slices.ContainsFunc(c.Engine.Args, func(s string) bool {
		return s == "--compilation-config" || strings.HasPrefix(s, "--compilation-config=") || strings.HasPrefix(s, "-cc")
	}) {
		return "", nil
	}
	name := strings.ReplaceAll(c.Model, "/", "__")
	if !filepath.IsLocal(name) || name == "." {
		return "", nil
	}
	dir := filepath.Join(root, ".cache", "vllm", "lanes", name)
	meta := maps.Clone(versions)
	if meta == nil {
		meta = map[string]string{}
	}
	meta["model"] = c.Model
	meta["compilation_config"] = fmt.Sprintf("%x", sha256.Sum256([]byte(`{"cache_dir": `+canonicalJSON(dir)+"}")))
	return dir, meta
}

func cacheVersions() map[string]string {
	m := map[string]string{}
	for _, pkg := range []string{"torch", "vllm"} {
		v, site := packageVersion(pkg)
		if v == "unknown" {
			continue
		}
		m[pkg] = v
		if pkg == "torch" {
			if b, err := os.ReadFile(filepath.Join(site, "torch", "version.py")); err == nil {
				if match := torchCUDA.FindSubmatch(b); len(match) == 2 {
					m["cuda"] = string(match[1])
				}
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("LOGOS_IMAGE_VERSION")); v != "" {
		m["image"] = v
	}
	return m
}
func cacheArtifacts(dir string) []string {
	if dir == "" {
		return nil
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return nil
	}
	rows, _ := os.ReadDir(dir)
	var paths []string
	for _, r := range rows {
		if r.IsDir() && (r.Name() == "torch_compile_cache" || strings.HasPrefix(r.Name(), "rank_")) {
			paths = append(paths, filepath.Join(dir, r.Name()))
		}
	}
	return paths
}

func purgeArtifacts(ctx context.Context, paths []string) bool {
	removed := false
	for _, p := range paths {
		if ctx.Err() != nil {
			break
		}
		if st, err := os.Lstat(p); err == nil && st.IsDir() {
			if os.RemoveAll(p) == nil {
				removed = true
			}
		}
	}
	return removed
}
func staleLaneArtifacts(dir string, meta map[string]string) []string {
	paths := cacheArtifacts(dir)
	if len(paths) == 0 {
		return nil
	}
	var old map[string]string
	b, err := os.ReadFile(filepath.Join(dir, "cache_meta.json"))
	if err == nil && json.Unmarshal(b, &old) == nil {
		match := true
		for k, v := range meta {
			if old[k] != v {
				match = false
				break
			}
		}
		if match {
			return nil
		}
	}
	return paths
}
func writeCacheMeta(dir string, meta map[string]string) {
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".meta-")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	err = json.NewEncoder(tmp).Encode(meta)
	if closeErr := tmp.Close(); err == nil && closeErr == nil {
		_ = os.Rename(tmp.Name(), filepath.Join(dir, "cache_meta.json"))
	}
}
func (r *recentOutput) compileFailure() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, terms := range [][]string{{"/.cache/vllm/torch_compile_cache/"}, {"/.cache/torch_inductor/"}, {"/torch_aot_compile/"}, {"/inductor_cache/"}, {"copy_misaligned_inputs", "Expected tensors only"}, {"CacheCompiledArtifact", "AssertionError"}, {"FileNotFoundError", "torch_compile_cache"}, {"vllm/compilation/caching.py", "KeyError"}} {
		if !slices.ContainsFunc(terms, func(s string) bool { return !bytes.Contains(r.bytes, []byte(s)) }) {
			return true
		}
	}
	return false
}
func (e *laneEngine) laneCache(c lane.Config) (string, map[string]string) {
	e.mu.Lock()
	root := cmp.Or(os.Getenv("LOGOS_WORKER_CACHE_ROOT"), e.cfg.Worker.Cache, e.cfg.Worker.Models)
	v := e.cacheVersions
	e.mu.Unlock()
	return cacheMetadata(c, root, v)
}

func (e *laneEngine) compileLock(dir string) *sync.RWMutex {
	lock, _ := e.compileLocks.LoadOrStore(dir, &sync.RWMutex{})
	return lock.(*sync.RWMutex)
}

// Until the first replica is ready its new rank directories have no metadata
// and look stale. Only clean an idle cache, then share it through startup.
func (e *laneEngine) beginCompile(ctx context.Context, dir string, meta map[string]string) func() {
	if dir == "" {
		return func() {}
	}
	lock := e.compileLock(dir)
	if lock.TryLock() {
		purgeArtifacts(ctx, staleLaneArtifacts(dir, meta))
		lock.Unlock()
	}
	lock.RLock()
	return sync.OnceFunc(lock.RUnlock)
}

// A failed launch can implicate a valid cache. Limit reactive purges across
// replicas and restarts of the same model, independently of version changes.
func (e *laneEngine) recoverCompileCache(ctx context.Context, model, dir string) bool {
	if ctx.Err() != nil || dir == "" {
		return false
	}
	lock := e.compileLock(dir)
	if !lock.TryLock() {
		return false
	}
	defer lock.Unlock()
	e.mu.Lock()
	if last, ok := e.cacheRecoveries[model]; ok && (last.IsZero() || time.Since(last) < time.Hour) {
		e.mu.Unlock()
		return false
	}
	if e.cacheRecoveries == nil {
		e.cacheRecoveries = make(map[string]time.Time)
	}
	// Reserve this model while doing filesystem work outside the lane lock.
	e.cacheRecoveries[model] = time.Time{}
	e.mu.Unlock()

	removed := purgeArtifacts(ctx, cacheArtifacts(dir))
	e.mu.Lock()
	if removed {
		e.cacheRecoveries[model] = time.Now()
	} else {
		delete(e.cacheRecoveries, model)
	}
	e.mu.Unlock()
	return removed && ctx.Err() == nil
}
