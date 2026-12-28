package worker

import (
	"testing"
	"time"
)

func TestTemporaryLanePerRankBudget(t *testing.T) {
	// 128 KiB per token over an 8192-token context and four sequences is 4 GiB across all heads.
	for _, tt := range []struct {
		name                                string
		tp, heads, bytes, observed, context int
		want                                string
	}{
		{"single rank", 1, 8, 131072, 0, 8192, "4G"},
		{"sharded", 4, 8, 131072, 0, 8192, "1G"},
		{"replicated", 16, 8, 131072, 0, 8192, "512M"},
		{"unknown geometry", 4, 0, 131072, 0, 8192, "4G"},
		{"observed per rank", 4, 8, 999999, 2048, 8192, "2G"},
		{"weight estimate", 4, 0, 0, 0, 0, "350M"},
		{"short context", 4, 8, 131072, 0, 4096, "512M"},
		{"bounded context", 4, 8, 131072, 0, 131072, "1G"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			data := coldFixture()
			devices := make([]map[string]int, tt.tp)
			for i := range devices {
				devices[i] = map[string]int{"memory_total_mb": 24000}
			}
			data["devices"] = map[string]any{"devices": devices}
			data["model_profiles"] = map[string]any{"org/model": map[string]any{
				"engine": "vllm", "residency_source": "hf", "base_residency_mb": 4000,
				"kv_per_token_bytes": tt.bytes, "num_key_value_heads": tt.heads,
				"max_context_length": tt.context, "tensor_parallel_size": tt.tp, "kv_budget_mb": tt.observed,
			}}
			r := NewRegistry(time.Minute)
			r.sessions[7] = &session{Snapshot: Snapshot{Provider: 7, HasStatus: true, Heartbeat: time.Now(), Runtime: coldRuntime(t, data)}}
			lane, err := r.NightlyLaneConfig(t.Context(), 7, "org/model", "temporary")
			if err != nil {
				t.Fatal(err)
			}
			options := lane["vllm_config"].(map[string]any)
			if got := options["kv_cache_memory_bytes"]; got != tt.want {
				t.Fatalf("per-rank KV %v, want %s", got, tt.want)
			}
		})
	}
}

func TestColdPlacementEstimatedKVRespectsHeadroom(t *testing.T) {
	data := coldFixture()
	profile := data["model_profiles"].(map[string]any)["org/model"].(map[string]any)
	delete(profile, "kv_cache_to_max_model_len_pairs")
	delete(profile, "kv_budget_mb")
	profile["kv_per_token_bytes"] = 131072
	profile["num_key_value_heads"] = 8
	s := &session{Snapshot: Snapshot{HasStatus: true, Capabilities: []string{"org/model"}, Runtime: coldRuntime(t, data)}}
	plan := planCold(s, "org/model")
	if plan == nil || plan.params["vllm_config"].(map[string]any)["kv_cache_memory_bytes"] != "2G" {
		t.Fatalf("expected 2 GiB per GPU: %+v", plan)
	}
	profile["kv_per_token_bytes"] = 524288
	s.Runtime = coldRuntime(t, data)
	if plan := planCold(s, "org/model"); plan != nil {
		t.Fatalf("oversized estimated cache escaped per-GPU check: %+v", plan)
	}
}

func TestTemporaryLaneUsesSelectedRankCount(t *testing.T) {
	data := coldFixture()
	data["devices"] = map[string]any{"devices": []map[string]int{{"memory_total_mb": 24000}, {"memory_total_mb": 24000}}}
	data["model_profiles"] = map[string]any{"org/model": map[string]any{
		"engine": "vllm", "residency_source": "hf", "base_residency_mb": 30000, "kv_per_token_bytes": 131072, "num_key_value_heads": 8,
	}}
	r, s, _ := residentRegistry(t, data)
	lane, err := r.NightlyLaneConfig(t.Context(), s.Provider, "org/model", "temporary")
	if err != nil {
		t.Fatal(err)
	}
	options := lane["vllm_config"].(map[string]any)
	if options["tensor_parallel_size"] != 2 || options["kv_cache_memory_bytes"] != "2G" {
		t.Fatal(options)
	}
}

func TestTemporaryLaneRejectsOversizeEstimateWithoutPairs(t *testing.T) {
	data := coldFixture()
	data["devices"] = map[string]any{"devices": []map[string]int{{"memory_total_mb": 8192}}}
	data["model_profiles"] = map[string]any{"org/model": map[string]any{
		"engine": "vllm", "residency_source": "hf", "base_residency_mb": 6500,
		"kv_per_token_bytes": 131072, "num_key_value_heads": 8,
	}}
	r, s, _ := residentRegistry(t, data)
	if cfg, err := r.NightlyLaneConfig(t.Context(), s.Provider, "org/model", "temporary"); err == nil {
		t.Fatalf("temporary lane exceeded available memory: %v", cfg)
	}
}
