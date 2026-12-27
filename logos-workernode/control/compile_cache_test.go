package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestOverlappingCompilesKeepUnpublishedArtifacts(t *testing.T) {
	e := &laneEngine{}
	dir := t.TempDir()
	meta := map[string]string{"model": "example"}
	seed := func(dir string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(dir, "rank_0"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	seed(dir)
	first := e.beginCompile(t.Context(), dir, meta)
	defer first()
	// The first launch removed the stale directory and vLLM now recreates it.
	seed(dir)
	second := e.beginCompile(t.Context(), dir, meta)
	defer second()
	first()
	if e.recoverCompileCache(t.Context(), "example", dir) || len(cacheArtifacts(dir)) != 1 {
		t.Fatal("parallel launch or failed sibling deleted in-progress compile artifacts")
	}
	other := t.TempDir()
	seed(other)
	if !e.recoverCompileCache(t.Context(), "another", other) {
		t.Fatal("independent cache blocked by an active compile")
	}
	second()
	if !e.recoverCompileCache(t.Context(), "example", dir) {
		t.Fatal("skipped recovery consumed the cooldown or left the cache busy")
	}
}

func installFailingCompiler(t *testing.T, binary string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", root)
	const child = `#!/bin/sh
echo "FileNotFoundError: torch_compile_cache" >&2
printf x >> "$LOGOS_WORKER_CACHE_ROOT/attempts"
exit 1
`
	if err := os.WriteFile(binary, []byte(child), 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "attempts")
}

func TestFailedReplicaDoesNotPurgeSiblingCompile(t *testing.T) {
	e, c := newTestLaneEngine(t)
	attempts := installFailingCompiler(t, c.Engine.Binary)
	dir, meta := e.laneCache(c)
	finish := e.beginCompile(t.Context(), dir, meta)
	defer finish()
	if err := os.MkdirAll(filepath.Join(dir, "torch_compile_cache"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := e.add(t.Context(), c, false); err == nil {
		t.Fatal("expected a failed engine launch")
	}
	if raw, err := os.ReadFile(attempts); err != nil || len(raw) != 1 {
		t.Fatalf("expected one launch without a retry, got %d attempts, err=%v", len(raw), err)
	}
	if len(cacheArtifacts(dir)) != 1 {
		t.Fatal("replica deleted the compiling sibling's cache")
	}
	finish()
	if !e.recoverCompileCache(t.Context(), c.Model, dir) {
		t.Fatal("failed replica kept the cache busy")
	}
}

func TestReactiveCacheRecoveryAcrossLaneRestarts(t *testing.T) {
	e, c := newTestLaneEngine(t)
	attempts := installFailingCompiler(t, c.Engine.Binary)
	for _, tc := range []struct {
		id, model string
		launches  int
		remaining int
	}{
		{"first", "model-a", 2, 0},
		{"replacement", "model-a", 1, 1},
		{"independent", "model-b", 2, 0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			c.ID, c.Model = &tc.id, tc.model
			dir, meta := e.laneCache(c)
			writeCacheMeta(dir, meta)
			if err := os.MkdirAll(filepath.Join(dir, "rank_0"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(attempts, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := e.add(t.Context(), c, false); err == nil {
				t.Fatal("expected a failed engine launch")
			}
			raw, err := os.ReadFile(attempts)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) != tc.launches {
				t.Errorf("started %d processes, want %d", len(raw), tc.launches)
			}
			if got := len(cacheArtifacts(dir)); got != tc.remaining {
				t.Errorf("remaining cache directories = %d, want %d", got, tc.remaining)
			}
		})
	}
}

func TestReactiveCacheRecoveryOnlyChargesSuccessfulPurges(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		e := &laneEngine{}
		const model = "example"
		recoverCache := func(ctx context.Context) bool {
			return e.recoverCompileCache(ctx, model, dir)
		}
		seed := func() {
			t.Helper()
			if err := os.MkdirAll(filepath.Join(dir, "torch_compile_cache"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		if recoverCache(t.Context()) {
			t.Fatal("retried with an empty cache")
		}
		seed()
		cancelled, cancel := context.WithCancel(t.Context())
		cancel()
		if recoverCache(cancelled) || len(cacheArtifacts(dir)) != 1 {
			t.Fatal("cancelled launch purged the cache or retried")
		}
		if !recoverCache(t.Context()) {
			t.Fatal("initial recovery refused")
		}
		seed()
		time.Sleep(time.Hour - time.Second)
		if recoverCache(t.Context()) {
			t.Fatal("recovered again before an hour elapsed")
		}
		time.Sleep(time.Second)
		if !recoverCache(t.Context()) {
			t.Fatal("recovery still blocked after an hour")
		}
	})
}
