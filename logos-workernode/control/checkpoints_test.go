package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckpointConversionPublishesOnlyCompleteShards(t *testing.T) {
	e, c := newTestLaneEngine(t)
	root := t.TempDir()
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", root)
	e.cfg.Engines.VLLM.Shard = true
	e.cfg.Engines.VLLM.ShardMinTP = 2
	e.cfg.Engines.VLLM.ConvertOnSpawn = false
	e.version = "fixture-2"
	c.Engine.TP = 2
	c.GPUs = "1,2"
	c.Engine.Quant = "fp8"
	pin := strings.Repeat("a", 40)
	c.Engine.Args = []string{"--trust_remote_code", "--revision=" + pin, "--code_revision", pin}
	target := filepath.Join(root, ".sharded_cache", c.Model, "rev-"+pin, "tp2")
	if err := os.MkdirAll(target, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "incomplete"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target+".rejected", []byte(`{"vllm_version":"fixture-2"}`), 0600); err != nil {
		t.Fatal(err)
	}
	for _, after := range []bool{false, true} {
		if path, err := e.prepareShards(t.Context(), c, after); err != nil || path != "" {
			t.Fatal(path, err)
		}
	}
	e.version = "fixture-3"
	const converter = `#!/bin/sh
set -eu
test "$CUDA_VISIBLE_DEVICES" = "1,2"
test "$4" = "--tensor-parallel-size" && test "$5" = "2"
test "$6" = "--output"
test "${14}" = "--trust-remote-code"
test "${15}" = "--revision"
test "${16}" = "$EXPECTED_COMMIT"
test "${17}" = "--code-revision"
test "${18}" = "$EXPECTED_COMMIT"
if [ "$MAKE_SHARD" = "yes" ]; then
 printf 'fixture' > "$7/model.safetensors"
fi
`
	bin := filepath.Join(filepath.Dir(c.Engine.Binary), "python")
	if err := os.WriteFile(bin, []byte(converter), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EXPECTED_COMMIT", pin)
	t.Setenv("MAKE_SHARD", "no")
	if _, err := e.prepareShards(t.Context(), c, true); err == nil || !strings.Contains(err.Error(), "did not write") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(target, "incomplete")); err != nil {
		t.Fatal("previous data removed before conversion succeeded")
	}
	t.Setenv("MAKE_SHARD", "yes")
	if got, err := e.prepareShards(t.Context(), c, true); err != nil || got != target {
		t.Fatal(got, err)
	}
	if _, err := os.Stat(filepath.Join(target, "incomplete")); !os.IsNotExist(err) {
		t.Fatal("stale directory retained")
	}
	marker, err := os.ReadFile(filepath.Join(target, shardMarker))
	if err != nil || !strings.Contains(string(marker), "tp=2") {
		t.Fatal(string(marker), err)
	}
	t.Setenv("MAKE_SHARD", "no")
	if got, err := e.prepareShards(t.Context(), c, false); err != nil || got != target {
		t.Fatal(got, err)
	}
	for _, args := range [][]string{nil, {"--revision=" + strings.Repeat("b", 40)}} {
		c.Engine.Args = args
		if got, err := e.prepareShards(t.Context(), c, false); err != nil || got != "" {
			t.Fatal("checkpoint reused for a different revision", got, err)
		}
	}
	c.Engine.Args = []string{"--speculative-config=custom"}
	if got, err := e.prepareShards(t.Context(), c, true); err != nil || got != "" {
		t.Fatal(got, err)
	}
}
