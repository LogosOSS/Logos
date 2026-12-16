package worker

import (
	"testing"
	"time"
)

func TestNightlyTemporaryLaneReusesConfigurationAndBudget(t *testing.T) {
	r := NewRegistry(time.Minute)
	data := coldFixture()
	s := &session{Snapshot: Snapshot{Provider: 7, HasStatus: true, Heartbeat: time.Now(), Runtime: coldRuntime(t, data)}}
	r.sessions[7] = s
	cfg, err := r.NightlyLaneConfig(t.Context(), 7, "org/model", "nightly-9")
	if err != nil || cfg["lane_id"] != "nightly-9" || cfg["vllm"] != true {
		t.Fatal(cfg, err)
	}
	v := cfg["vllm_config"].(map[string]any)
	if v["kv_cache_memory_bytes"] != "1G" || v["tensor_parallel_size"] != 2 {
		t.Fatal(v)
	}
	data["lanes"] = []any{map[string]any{"model": "org/model", "lane_id": "old", "lane_config": map[string]any{"vllm": true, "model": "org/model", "gpu_devices": "1,2", "vllm_config": map[string]any{"custom": true}}}}
	s.Runtime = coldRuntime(t, data)
	cfg, err = r.NightlyLaneConfig(t.Context(), 7, "org/model", "nightly-10")
	if err != nil || cfg["gpu_devices"] != "" || cfg["vllm_config"].(map[string]any)["custom"] != true {
		t.Fatal(cfg, err)
	}
}
