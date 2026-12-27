package main

import (
	"testing"

	"logos.local/worker/device"
	"logos.local/worker/settings"
)

func TestRuntimeReportsOnlyFixedEngineContext(t *testing.T) {
	cfg := settings.Defaults()
	cfg.Logos.Configured = []string{"fixed", "auto", "metadata", "unset"}
	cfg.Logos.Overrides = map[string]map[string]any{
		"metadata": {"max_model_len": 32768},
		"fixed":    {"max_model_len": 32768},
	}
	cfg.Engines.VLLM.Overrides = map[string]map[string]any{
		"fixed": {"max_model_len": " 131072.0 ", "tensor_parallel_size": 2},
		"auto":  {"max_model_len": 0, "kv_cache_memory_bytes": "2G"},
		"unset": {"max_model_len": nil},
	}
	gpu := device.NewNvidiaAt("")
	e := &laneEngine{cfg: cfg, gpu: gpu, health: gpu.LiveHealth()}
	status, err := e.Runtime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	configured := status["configured_vllm_by_model"].(map[string]map[string]any)
	if fixed := configured["fixed"]; fixed["max_model_len"] != 131072 || fixed["tensor_parallel_size"] != 2 {
		t.Errorf("fixed override missing: %v", fixed)
	}
	if configured["auto"]["kv_cache_memory_bytes"] != "2G" {
		t.Error("automatic context lost its KV pin")
	}
	for _, model := range []string{"auto", "metadata", "unset"} {
		if _, ok := configured[model]["max_model_len"]; ok {
			t.Errorf("%s unexpectedly fixed the context", model)
		}
	}
}

func TestRuntimeReportsRustOptInWithoutModelEnvironment(t *testing.T) {
	cfg := settings.Defaults()
	cfg.Logos.Configured = []string{"text", "ordinary"}
	cfg.Engines.VLLM.Overrides = map[string]map[string]any{
		"text":     {"env_overrides": map[string]any{"VLLM_USE_RUST_FRONTEND": "1", "HF_TOKEN": "fixture-value"}},
		"ordinary": {"env_overrides": map[string]any{"HF_TOKEN": "fixture-value"}},
	}
	e := newLaneEngine(cfg)
	status, err := e.Runtime(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	configured := status["configured_vllm_by_model"].(map[string]map[string]any)
	if len(configured) != 1 || len(configured["text"]) != 1 || configured["text"]["rust_text_only"] != true {
		t.Fatal("configured model status must project only the enabled Rust flag")
	}
}
