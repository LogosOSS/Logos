package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"logos.local/worker/lane"
)

func TestRAMPlannerBudgetsReplicasAndKeepsUnsleepableFirst(t *testing.T) {
	input := []cacheCandidate{{name: "sleep", size: 4 * mib, sleep: true, replicas: 2, asleep: 1, resident: 1000}, {name: "large", size: 10 * mib, sleep: true, replicas: 1, resident: 200}, {name: "forced", size: 9 * mib}}
	plan, floor := planRAM(input, 8192+1200+4, 40000, 0)
	if floor != 9392 || len(plan) != 2 || plan[0].name != "forced" || plan[1].name != "sleep" {
		t.Fatal(plan, floor)
	}
}
func TestRAMCopyKeepsWeightSymlinksAndDiskReserve(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	rev := strings.Repeat("a", 40)
	for _, p := range []string{"refs", "blobs", "snapshots/" + rev} {
		if err := os.MkdirAll(filepath.Join(src, p), 0755); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Create(filepath.Join(src, "blobs", "one"))
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate(11 * mib); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = os.WriteFile(filepath.Join(src, "refs", "main"), []byte(rev), 0644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join("snapshots", rev, "model.safetensors")
	if err = os.Symlink("../../blobs/one", filepath.Join(src, link)); err != nil {
		t.Fatal(err)
	}
	if err = copyRAMSnapshot(t.Context(), src, dst, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Lstat(filepath.Join(dst, link)); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatal(st, err)
	}
	if entry, ok := cacheInventory(dst); !ok || entry.size >= 12*mib || entry.revision != rev {
		t.Fatal(entry, ok)
	}
	if err = copyRAMSnapshot(t.Context(), src, t.TempDir(), func() bool { return false }); err == nil {
		t.Fatal("copied below reserve")
	}
	if err = os.Symlink("/outside", filepath.Join(src, "bad")); err != nil {
		t.Fatal(err)
	}
	if err = copyRAMSnapshot(t.Context(), src, t.TempDir(), func() bool { return true }); err == nil {
		t.Fatal("copied escaping symlink")
	}
}
func TestLiveArgvReportsOnlyComparableControls(t *testing.T) {
	p, b := launchControls([]string{"--kv-cache-dtype", "fp8", "-sc", `{"method":"qwen3_5_mtp","num_speculative_tokens":3}`})
	if p["kv_cache_dtype"] != "fp8" || p["speculative_config"] != `{"method":"mtp","num_speculative_tokens":3}` || !slices.Contains(b, "speculative_config") {
		t.Fatal(p, b)
	}
	p, _ = launchControls([]string{"--speculative-config", `{"model":"private/path"}`})
	if p["speculative_config"] != "custom" {
		t.Fatal(p)
	}
	p, _ = launchControls([]string{"-c", "private.yaml"})
	if len(p) > 0 {
		t.Fatal(p)
	}
}
func TestModelPathHonorsPinnedRevisionAndLoRACompleteness(t *testing.T) {
	root := t.TempDir()
	hub := filepath.Join(root, "hub")
	model := "org/model"
	sha := strings.Repeat("a", 40)
	dir := filepath.Join(cacheModelDir(hub, model), "snapshots", sha)
	adapter := filepath.Join(dir, "adapter")
	if err := os.MkdirAll(adapter, 0755); err != nil {
		t.Fatal(err)
	}
	c, _ := lane.Decode(map[string]any{"model": model})
	cmd := lane.Launch{Args: []string{"vllm", "serve", model, "--revision", sha, "--lora-modules", "a={model_path}/adapter"}, Env: map[string]string{"HF_HOME": root, "HF_HUB_OFFLINE": "1"}}
	if err := expandModelPath(t.Context(), c, &cmd); err == nil {
		t.Fatal("partial adapter accepted")
	}
	for _, name := range []string{"adapter_config.json", "adapter_model.bin"} {
		if err := os.WriteFile(filepath.Join(adapter, name), nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := expandModelPath(t.Context(), c, &cmd); err != nil || cmd.Args[len(cmd.Args)-1] != "a="+adapter {
		t.Fatal(cmd.Args, err)
	}
}

func TestRAMCacheRevisionAndEviction(t *testing.T) {
	disk, ram := t.TempDir(), t.TempDir()
	t.Setenv("HF_HOME", disk)
	const name = "fixture/small"
	src := cacheModelDir(filepath.Join(disk, "hub"), name)
	dst := cacheModelDir(filepath.Join(ram, "hub"), name)
	install := func(rev string) {
		t.Helper()
		dir := filepath.Join(src, "snapshots", rev)
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(src, "refs"), 0755); err != nil {
			t.Fatal(err)
		}
		file, err := os.Create(filepath.Join(dir, "model.safetensors"))
		if err != nil {
			t.Fatal(err)
		}
		if err = file.Truncate(10 * mib); err != nil {
			t.Fatal(err)
		}
		if err = file.Close(); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(src, "refs", "main"), []byte(rev), 0644); err != nil {
			t.Fatal(err)
		}
	}
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	install(first)
	t.Setenv("LOGOS_TMPFS_CACHE_PATH", disk)
	e := &laneEngine{}
	e.initRAMCache()
	if e.ram != nil {
		t.Fatal("cache may not evict from the source directory")
	}
	t.Setenv("LOGOS_TMPFS_CACHE_PATH", ram)
	e.initRAMCache()
	if e.ram == nil {
		t.Fatal("independent cache not initialized")
	}
	e.cfg.Logos.Configured = []string{name}
	e.profiles = map[string]map[string]any{name: {"base_residency_mb": 256, "host_ram_residual_mb": 64}}
	available := float64(16000)
	memory := func() map[string]any { return map[string]any{"total_mb": 32000.0, "available_mb": available} }
	diskSpace := func(string) map[string]any { return map[string]any{"total_mb": 12000.0, "free_mb": 8000.0} }
	plan := func() { e.replanRAM(t.Context(), memory, diskSpace) }
	check := func(rev string) {
		t.Helper()
		entry, exists := cacheInventory(dst)
		if exists != (rev != "") || entry.revision != rev || e.ram.entries[name].revision != rev {
			t.Fatalf("want revision %q, inventory=%v index=%v", rev, entry, e.ram.entries)
		}
	}
	plan()
	check(first)
	e.initRAMCache()
	check(first)
	plan()
	install(second)
	e.calibratingModel = name
	plan()
	check(first)
	e.calibratingModel = ""
	plan()
	check("") // replacement must remain eligible for the full quiet period
	e.ram.since[name] = time.Now().Add(-4 * time.Minute)
	plan()
	check(second)
	available = 4096
	plan()
	check("")
	if _, ok := e.ram.since[name]; ok {
		t.Fatal("reserve pressure did not reset the quiet period")
	}
	if entry, ok := cacheInventory(src); !ok || entry.revision != second {
		t.Fatal("disk source changed during eviction")
	}
	// A cold probe checks the remaining headroom after the tmpfs copy has landed.
	available = 16000
	e.profiles[name]["host_ram_mb"] = 5000
	memoryAfterCopy := func() map[string]any {
		if _, ok := e.ram.entries[name]; ok {
			available = 4096
		}
		return memory()
	}
	probe := e.budgetedProbe(func(context.Context, map[string]any, int, bool, string) (probeMeasurement, error) {
		t.Fatal("probe spawned after memory pressure")
		return probeMeasurement{}, nil
	}, nil, memoryAfterCopy, diskSpace)
	got, err := probe(t.Context(), map[string]any{"model": name, "tensor_parallel_size": 1}, 1, true, "")
	if err != nil || got.Result["retryable_fatal_reason"] != "host-ram-pressure" || e.ram.probe != "" {
		t.Fatal(err, got)
	}
	check(second)
	plan()
	check("")
}

func TestRAMCacheLiveLaneProtectsItsOwnWeights(t *testing.T) {
	c, err := lane.Decode(map[string]any{"lane_id": "one", "model": "fixture/small", "vllm_config": map[string]any{"enable_sleep_mode": true}})
	if err != nil {
		t.Fatal(err)
	}
	live := &managedLane{config: c, ramHome: t.TempDir(), sleeping: "sleeping"}
	e := &laneEngine{lanes: map[string]*managedLane{"one": live}}
	row := e.ramCandidatesLocked()[c.Model]
	if !row.sleep || row.replicas != 1 || row.asleep != 1 || !e.usesRAMLocked(c.Model) {
		t.Fatal(row)
	}
	live.exitCode = new(int)
	if e.usesRAMLocked(c.Model) {
		t.Fatal("exited lane still pins weights")
	}
}
