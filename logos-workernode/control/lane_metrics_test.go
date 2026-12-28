package main

import "testing"

func TestMetricsIgnoreInvalidSamplesAndCombineCounters(t *testing.T) {
	raw := `# fixture
vllm:num_requests_waiting{model="foo\"}bar"} 5
vllm:num_requests_running 2
vllm:kv_cache_usage_perc 0.125
vllm:prefix_cache_queries_total 20
vllm:gpu_prefix_cache_queries_total 12
vllm:prefix_cache_hits_total 24
vllm:spec_decode_num_draft_tokens_total 40
vllm:spec_decode_num_accepted_tokens_total 10
vllm:time_to_first_token_seconds_bucket{le="0.5"} 99
vllm:time_to_first_token_seconds_count 100
vllm:generation_tokens_total 42
vllm:cache_config_info{cache_dtype="fp8"} 1
vllm:num_requests_running NaN
vllm:num_requests_running +Inf
vllm:num_requests_running{broken="label} 12
vllm:num_requests_running{}
`
	m, counts := vllmMetrics(raw)
	for key, want := range map[string]any{"queue_waiting": 5.0, "requests_running": 2.0, "gpu_cache_usage_percent": 12.5, "prefix_cache_hit_rate": 0.75, "mtp_acceptance_rate": 0.25, "generation_tokens_total": 42.0, "resolved_kv_cache_dtype": "fp8"} {
		if m[key] != want {
			t.Errorf("%s=%v, want %v", key, m[key], want)
		}
	}
	if counts["time_to_first_token_seconds_count"] != 100 || m["ttft_histogram"].(map[string]float64)["0.5"] != 99 {
		t.Fatal(m, counts)
	}
}

func TestCacheUsagePublishedInPercent(t *testing.T) {
	for _, name := range []string{"gpu_cache_usage_perc", "gpu_cache_usage_percent", "kv_cache_usage_perc", "kv_cache_usage_percent"} {
		m, _ := vllmMetrics("vllm:" + name + " 0.95")
		if got := m["gpu_cache_usage_percent"]; got != 95.0 {
			t.Errorf("%s = %v", name, got)
		}
	}
}

func TestLegacyPrefixGaugeOverridesCountersAndRejectsBrokenEscapes(t *testing.T) {
	raw := `vllm:prefix_cache_hit_rate 0.6
vllm:prefix_cache_queries_total 20
vllm:prefix_cache_hits_total 18
vllm:prefix_cache_hit_rate{model="bad\q"} 0.1`
	m, _ := vllmMetrics(raw)
	if got := m["prefix_cache_hit_rate"]; got != 0.6 {
		t.Fatalf("prefix hit rate=%v", got)
	}
}
