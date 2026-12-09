package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
