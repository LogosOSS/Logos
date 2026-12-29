package settings

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReadExistingWorkerConfigs(t *testing.T) {
	for _, name := range []string{"config.yml", "config.example.yml", "config.example.mlx.yml"} {
		t.Run(name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", name))
			if err != nil {
				t.Fatal(err)
			}
			c, err := Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			if c.Worker.PortStart < 1 || c.Worker.Performance < 1 {
				t.Fatal(c.Worker)
			}
			for _, e := range c.Entries {
				if e.Name == "" || !slices.Contains(c.Logos.Configured, e.Name) {
					t.Fatal(e)
				}
			}
		})
	}
}
func TestDecodeLegacyModelStoreAndNormalizedOverrides(t *testing.T) {
	c, err := Decode([]byte(`
engines:
  ollama: {gpu_devices: 0, models_path: /usr/share/ollama/.ollama/models/sub}
  vllm:
    allowed_media_domains: [Example.COM, example.com]
    model_overrides: {inline: {kv_cache_memory_bytes: 8G}}
logos:
  capabilities_models: [plain, {model: inline, kv_cache_memory_bytes: 4G}, {model: other, kv_cache_memory_bytes: 2G}]
  capabilities_overrides: {inline: {base_residency_mb: 5}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Worker.GPUs != "0" || c.Worker.Models != DefaultModelStore+"/sub" || !slices.Equal(c.Engines.VLLM.Domains, []string{"example.com"}) {
		t.Fatal(c.Worker, c.Engines.VLLM.Domains)
	}
	if got := c.Logos.Overrides["inline"]["kv_budget_mb"]; got != 4096.0 {
		t.Fatal(got)
	}
	if got := c.Entries[1].Capability["base_residency_mb"]; got != 5 {
		t.Fatal(got)
	}
	if c.Engines.VLLM.Overrides["inline"]["kv_cache_memory_bytes"] != "8G" || c.Engines.VLLM.Overrides["other"]["kv_cache_memory_bytes"] != "2G" {
		t.Fatal(c.Engines.VLLM.Overrides)
	}
	if _, present := c.Entries[1].Capability["kv_budget_mb"]; present {
		t.Fatal("modified original calibration plan")
	}
}
func TestDecodeRejectsInvalidSettings(t *testing.T) {
	for _, raw := range []string{"worker: {gpu_devices: GPU-123}", "worker: {lane_port_end: 2}", "worker: {gpu_performance_score: 0}", "engines: {vllm: {allowed_media_domains: ['*']}}", "logos: {reconnect_backoff_seconds: 0}", "logos: {capabilities_models: [{model: example, kv_cache_memory_bytes: OOPS}]}", "worker: [bad yaml"} {
		if _, err := Decode([]byte(raw)); err == nil {
			t.Fatal(raw)
		}
	}
}
func TestEnvironmentWinsOverConfigAndDotEnv(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LOGOS_WORKER_NODE_CONFIG", filepath.Join(dir, "config.yml"))
	t.Setenv("LOGOS_API_KEY", "process-value")
	t.Setenv("LOGOS_WORKER_CACHE_ROOT", "")
	t.Setenv("LOGOS_ALLOW_INSECURE_HTTP", "YES")
	t.Setenv("MAX_LANES", "4")
	t.Setenv("LOGOS_URL", "https://example.invalid")
	os.WriteFile(filepath.Join(dir, ".env"), []byte("LOGOS_API_KEY=file-value\n"), 0600)
	os.WriteFile(filepath.Join(dir, "config.yml"), []byte("worker: {cache_path: /models/test}\nlogos: {shared_key: ignored}"), 0600)
	c, err := Load()
	if err != nil || c.Logos.Key != "process-value" || !c.Logos.Insecure || !c.Logos.Enabled || c.Worker.MaxLanes != 4 || os.Getenv("LOGOS_WORKER_CACHE_ROOT") != "/models/test" {
		t.Fatal(err, c.Worker)
	}
	t.Setenv("MAX_LANES", "4.1")
	if _, err := Load(); err == nil {
		t.Fatal("invalid environment integer")
	}
}

func TestDecodeKeepsPerformanceScoreForTheNodeSettingsImport(t *testing.T) {
	c, err := Decode([]byte("worker:\n  gpu_performance_score: 40\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.NodeSettings["gpu_performance_score"] != 40 {
		t.Fatal(c.NodeSettings)
	}
	c, err = Decode([]byte("worker:\n  port: 80\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, present := c.NodeSettings["gpu_performance_score"]; present {
		t.Fatal("a default must not be imported", c.NodeSettings)
	}
}

func TestDecodeKeepsLogosIntervalsForTheNodeSettingsImport(t *testing.T) {
	c, err := Decode([]byte("logos:\n  heartbeat_interval_seconds: 7\n  vllm_metrics_interval_seconds: 20\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.NodeSettings["heartbeat_interval_seconds"] != 7 || c.NodeSettings["vllm_metrics_interval_seconds"] != 20 || len(c.NodeSettings) != 2 {
		t.Fatal(c.NodeSettings)
	}
}

func TestDecodeKeepsPrefetchForTheNodeSettingsImport(t *testing.T) {
	c, err := Decode([]byte("worker:\n  prefetch_missing_models: false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.NodeSettings["prefetch_missing_models"] != false || len(c.NodeSettings) != 1 {
		t.Fatal(c.NodeSettings)
	}
}

func TestDecodeKeepsEngineValuesForTheNodeSettingsImport(t *testing.T) {
	c, err := Decode([]byte("engines:\n  vllm:\n    disable_sleep_mode: true\n    nccl_debug: warn\n    flashinfer_loglevel: 3\n    allowed_media_domains: [media.example.com]\n    metrics_path: /metrics\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"disable_sleep_mode", "nccl_debug", "flashinfer_loglevel", "allowed_media_domains"} {
		if _, present := c.NodeSettings[key]; !present {
			t.Fatal(key, c.NodeSettings)
		}
	}
	if _, present := c.NodeSettings["metrics_path"]; present || len(c.NodeSettings) != 4 {
		t.Fatal("metrics settings stay on the host", c.NodeSettings)
	}
}
