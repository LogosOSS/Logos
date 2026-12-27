package lane

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"logos.local/worker/device"
	"logos.local/worker/settings"
)

func TestPlacementExcludesFaultedReservedAndStartingGPUs(t *testing.T) {
	s := device.ParseNvidia("0,GPU-a,A40,5,46080,2,41,90,8.6\n1,GPU-b,A40,5,46080,2,41,90,8.6\n2,GPU-c,A40,5,46080,2,41,90,8.6\n3,GPU-d,A40,5,46080,2,41,90,8.6")
	s.Faulted = []int{1}
	c, err := Decode(map[string]any{"model": "a/b"})
	if err != nil {
		t.Fatal(err)
	}
	w := settings.Defaults()
	p, err := Place(c, w, s, nil, []Resident{{Devices: []int{2}, Starting: true}}, []int{0})
	if err != nil || p.GPUs != "3" {
		t.Fatalf("placement %q %v", p.GPUs, err)
	}
	c.GPUs = "1"
	if _, err = Place(c, w, s, nil, nil, nil); err == nil {
		t.Fatal("faulted explicit selection was accepted")
	}
	c.GPUs = ""
	c.Engine.Env["CUDA_VISIBLE_DEVICES"] = "0,1"
	if _, err = Place(c, w, s, nil, nil, nil); err == nil {
		t.Fatal("faulted environment selection was accepted")
	}
}

func TestLaunchKeepsLoopbackMediaAndRankEnvironment(t *testing.T) {
	w := settings.Defaults()
	w.Engines.VLLM.Args = []string{"--hos=0.0.0.0", "--host", "localhost"}
	w.Engines.VLLM.Domains = []string{"media.example.org"}
	t.Setenv("RANK", "99")
	c, err := Decode(map[string]any{"model": "Qwen/Qwen3", "gpu_devices": "1,2", "vllm_config": map[string]any{"tensor_parallel_size": 2, "vllm_binary": os.Args[0], "enable_sleep_mode": true, "env_overrides": map[string]string{"VLLM_MEDIA_URL_ALLOW_REDIRECTS": "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	l, err := c.Launch(w, 7843, nil, 48000, "7.5", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"127.0.0.1", "7843", "TRITON_ATTN", "--enable-sleep-mode", "media.example.org"} {
		if !slices.Contains(l.Args, v) {
			t.Errorf("missing argument %s: %v", v, l.Args)
		}
	}
	if _, exists := l.Env["RANK"]; exists || l.Env["CUDA_VISIBLE_DEVICES"] != "1,2" || l.Env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] != "0" || l.Env["VLLM_SERVER_DEV_MODE"] != "1" || strings.Contains(strings.Join(l.Args, " "), "0.0.0.0") {
		t.Fatalf("unsafe launch: %v", l.Args)
	}
	w.Engines.VLLM.Args = []string{"--allowed_local_media_path=/"}
	if _, err = c.Launch(w, 7843, nil, 0, "", ""); err == nil {
		t.Fatal("media override accepted")
	}
}

func TestLaunchParallelismMemoryAndTemplate(t *testing.T) {
	c, err := Decode(map[string]any{"model": "a/b", "vllm_config": map[string]any{"tensor_parallel_size": 2, "kv_cache_memory_bytes": "2G", "extra_args": []string{"-pp=2"}}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := c.GPUCount([]string{"-dp", "2"})
	if err != nil || n != 8 {
		t.Fatalf("%d: %v", n, err)
	}
	profile := map[string]any{"residency_source": "calibrated", "tensor_parallel_size": 2, "kv_budget_mb": 1024, "loaded_vram_mb": 12288, "base_residency_mb": 12288}
	if got := VRAM(profile, 12288, 2, 2048); got != 14336 {
		t.Fatal(got)
	}
	if a := AttentionBackend("", []string{"-ac", `{"backend":"X"}`}, "7.5"); a != "" {
		t.Fatal(a)
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(outside, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGOS_CHAT_TEMPLATE_DIR", dir)
	if err := os.Symlink(outside, filepath.Join(dir, "unsafe")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveTemplate("unsafe"); err == nil {
		t.Fatal("template escaped directory")
	}
}

func TestSavedQuotedLaneOverrides(t *testing.T) {
	c, err := Decode(map[string]any{"model": "startup", "num_parallel": "3", "flash_attention": "off", "vllm_config": map[string]any{"tensor_parallel_size": "2", "enable_sleep_mode": "yes", "gpu_memory_utilization": "0.75", "cpu_offload_gb": "6"}})
	if err != nil || c.Flash || c.Parallel != 3 || c.Engine.TP != 2 || !c.Engine.Sleep || c.Engine.GMU == nil || *c.Engine.GMU != .75 || c.Engine.Offload != 6 {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := Decode(map[string]any{"model": "bad", "num_parallel": "1.5"}); err == nil {
		t.Fatal("fractional integer was accepted")
	}
}

func TestAutoTPPrefersCalibratedGeometryBeforeSizingHeuristic(t *testing.T) {
	s := device.ParseNvidia("0,G0,A,0,10000,0,35,2,8.0\n1,G1,A,0,10000,0,35,2,8.0")
	c, _ := Decode(map[string]any{"model": "m"})
	for _, tc := range []struct {
		p    map[string]any
		want int
	}{{map[string]any{"base_residency_mb": 12000}, 2}, {map[string]any{"base_residency_mb": 12000, "residency_source": "calibrated", "tensor_parallel_size": 1}, 1}, {map[string]any{"tensor_parallel_size": 4}, 2}} {
		if x := c.WithAutoTP(s, tc.p); x.Engine.TP != tc.want {
			t.Fatal(tc, x.Engine.TP)
		}
	}
	c.AutoTP = false
	if x := c.WithAutoTP(s, map[string]any{"tensor_parallel_size": 2}); x.Engine.TP != 1 {
		t.Fatal(x)
	}
}

func TestPlacementAccountsForSharedReplicasAndNightlyReserve(t *testing.T) {
	cfg, err := Decode(map[string]any{"model": "fixture/small", "vllm_config": map[string]any{"tensor_parallel_size": 2}})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Engine.KV = "1G"
	w := settings.Defaults()
	snap := device.ParseNvidia("0,GPU-a,fixture,5,16000,2,41,90,8.6\n1,GPU-b,fixture,5,16000,2,41,90,8.6\n2,GPU-c,fixture,5,16000,2,41,90,8.6\n3,GPU-d,fixture,5,16000,2,41,90,8.6")
	if len(snap.Devices) != 4 {
		t.Fatal(snap)
	}
	profile := map[string]any{"base_residency_mb": 8000.0}
	estimate := Estimate(cfg, profile)
	if estimate <= 8000 {
		t.Fatal(estimate)
	}
	replica := Resident{Devices: []int{0, 1}, Share: 12500, Awake: true}
	got, err := Place(cfg, w, snap, profile, []Resident{replica}, nil)
	if err != nil || got.GPUs != "2,3" {
		t.Fatal(got.GPUs, err)
	}
	for i := range snap.Devices {
		snap.Devices[i].Free = estimate/2 + 200
	}
	if _, err := Place(cfg, w, snap, profile, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := PlaceWithBudget(cfg, w, snap, profile, nil, nil, true); err == nil {
		t.Fatal("nightly placement consumed reserve")
	}
	if _, err := Place(cfg, w, snap, profile, nil, []int{1, 2, 3}); err == nil {
		t.Fatal("insufficient free GPUs accepted")
	}
	cfg.Engine.KV = ""
	for _, tc := range []struct {
		profile map[string]any
		want    float64
	}{
		{map[string]any{"base_residency_mb": 1000.0, "kv_budget_mb": 120.0}, 1120},
		{map[string]any{"base_residency_mb": 1000.0, "loaded_vram_mb": 1200.0}, 1200},
		{map[string]any{"base_residency_mb": 1000.0}, 1350},
		{map[string]any{"loaded_vram_mb": 4000.0}, 4000},
	} {
		if n := Estimate(cfg, tc.profile); n != tc.want {
			t.Error(n, tc.want)
		}
	}
}

func TestRustAutoReadsOnlyTheWorkerSetting(t *testing.T) {
	for _, value := range []string{"1", " True ", "YES", "on"} {
		t.Setenv(rustAutoEnv, value)
		if !RustAuto() {
			t.Errorf("selection %q should enable automatic mode", value)
		}
	}
	for _, value := range []string{"", "0", "false", "auto", "unknown"} {
		t.Setenv(rustAutoEnv, value)
		if RustAuto() {
			t.Errorf("selection %q should keep the Python server", value)
		}
	}
}

func TestServerFixedByCalibrationBeforeServing(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "vllm")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	w := settings.Defaults()
	w.Engines.VLLM.Domains = []string{"media.example"}
	c := defaults()
	c.Model = "fixture/model"
	c.Engine.Binary = bin
	c.Engine.TP = 1
	c.Engine.Env = map[string]string{rustAutoEnv: "1", rustSelectionEnv: "1", "VLLM_MEDIA_URL_ALLOW_REDIRECTS": "1"}
	t.Setenv(rustSelectionEnv, "1")
	profile := map[string]any{"residency_source": "calibrated", "vllm_api_server": "rust", "tensor_parallel_size": 1}
	check := func(profile map[string]any, rust bool) {
		t.Helper()
		cmd, err := c.Launch(w, 8000, profile, 0, "", "/cache/fixture-shards")
		if err != nil {
			t.Fatal(err)
		}
		if cmd.Args[0] != bin || cmd.Args[2] != "/cache/fixture-shards" || cmd.Rust() != rust {
			t.Fatal(cmd.Args)
		}
		if cmd.Env[rustSelectionEnv] == "auto" || cmd.Env["VLLM_MEDIA_URL_ALLOW_REDIRECTS"] != cmd.Env[rustSelectionEnv] {
			t.Fatal("wrong server or redirect setting")
		}
		if slices.Contains(cmd.Args, "--language-model-only") != rust ||
			slices.Contains(cmd.Args, "media.example") == rust ||
			slices.Contains(cmd.Args, "logos-media-disabled.invalid") != rust {
			t.Fatal(cmd.Args, cmd.Env[rustSelectionEnv])
		}
	}
	t.Setenv(rustAutoEnv, "0")
	check(profile, false)
	t.Setenv(rustAutoEnv, "yes")
	check(nil, false)
	check(profile, true)
	c.Engine.TP = 2
	check(profile, false)
	profile["calibrations_by_tp"] = []any{map[string]any{"tp": 2, "vllm_api_server": "rust"}}
	check(profile, true)
	c.Engine.TP = 1
	check(profile, false)
	delete(profile, "calibrations_by_tp")
	profile["vllm_api_server"] = "python"
	check(profile, false)
	profile["vllm_api_server"] = "rust"
	for _, flag := range []string{"--config=cfg.yml", "--port=1", "--uds", "--no-language-model-only", "--no_language_model_only", "--allowed-media-domains", "--allowed-local-media-path"} {
		c.Engine.Args = []string{"--extra", "text", flag}
		if _, err := c.Launch(w, 8000, profile, 0, "", ""); err == nil {
			t.Errorf("accepted reserved flag %s", flag)
		}
	}
}
