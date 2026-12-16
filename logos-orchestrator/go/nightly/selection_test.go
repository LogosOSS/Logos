package nightly

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"testing"
)

func TestRankingMatchesCompleteOriginalPolicyHistory(t *testing.T) {
	f, e := os.Open("testdata/selection.json.gz")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	z, e := gzip.NewReader(f)
	if e != nil {
		t.Fatal(e)
	}
	defer z.Close()
	b, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	var cases []struct {
		Runs     []measurement
		Workload string
		Detail   int64
		Expected json.RawMessage
	}
	if e = decode(b, &cases); e != nil {
		t.Fatal(e)
	}
	if len(cases) < 10 {
		t.Fatal("missing policy cases")
	}
	for i, c := range cases {
		got := summarize(c.Runs, c.Workload, c.Detail)
		b, e = json.Marshal(got)
		if e != nil {
			t.Fatal(e)
		}
		var actual, want any
		json.Unmarshal(b, &actual)
		json.Unmarshal(c.Expected, &want)
		if !reflect.DeepEqual(actual, want) {
			t.Fatalf("case %d: %s vs %s", i, b, c.Expected)
		}
	}
}
func TestNodeBenchmarkViewsThroughDatabase(t *testing.T) {
	db := isolatedDB(t)
	_, e := db.Exec(`CREATE TABLE model_provider_benchmarks(id int primary key,model_provider_id int,configuration jsonb,metrics jsonb,sample_size int,recorded_at timestamptz);
 INSERT INTO model_provider_benchmarks VALUES(5,39,'{"workload":{"id":"a"},"nightly":{"series_key":"series","baseline_id":5},"serving":{"kv_cache_memory":256}}','{"request_totals":{"total":1,"successful":1,"incomplete":0,"errored":0},"aggregate_output_tokens_per_second":10,"replay_samples":[{"source_log_id":8,"output_tokens":4,"finish_reason":"stop"}],"request_latency_ms":{"successful":{"mean":63,"percentiles":{"p95":70}}}}',1,now())`)
	if e != nil {
		t.Fatal(e)
	}
	api := API{DB: db}
	v, e := api.BenchmarkInsights(context.Background(), 28, map[string]map[string]any{"demo": {"kv_cache_memory": 832}})
	if e != nil {
		t.Fatal(e)
	}
	demo := v["demo"]
	if demo["eligible_for_comparison"] != true || obj(demo["current"])["kv_cache_memory_bytes"] != 832 {
		t.Fatal(v)
	}
	result := obj(demo["best_eligible"])
	if result["baseline_throughput"] != 10.0 || result["latency_s"] != 0.063 || obj(result["settings"])["kv_cache_memory_bytes"] != json.Number("256") {
		t.Fatal(result)
	}
}

func TestNightlyAdoptionRequiresAnIndependentLatencyConfirmation(t *testing.T) {
	run := func(id int64, median, tail int, params data) measurement {
		return measurement{ID: id, SampleSize: 1, Configuration: data{
			"workload": data{"id": "frozen"},
			"nightly":  data{"baseline_id": 1, "series_key": "series", "selection_policy": selectionPolicy, "parameters": params},
		}, Metrics: data{
			"request_totals":     data{"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
			"request_latency_ms": data{"successful": data{"percentiles": data{"p50": median, "p95": tail}}},
			"replay_samples":     []any{data{"source_log_id": 8, "output_tokens": 4, "finish_reason": "stop"}},
		}}
	}
	search := data{"workload_id": "frozen", "series_key": "series"}
	b := run(1, 60, 90, data{})
	params := data{"max_num_seqs": 8, "max_num_batched_tokens": 128, "kv_cache_dtype": "fp8", "enable_prefix_caching": true, "speculative_config": ngram}
	trial := run(2, 54, 85, params)
	confirm := run(3, 55, 90, params)
	if got := qualifiedAdoption(b, trial, confirm, search); got["benchmark_id"] != int64(3) || got["trial_benchmark_id"] != int64(2) || got["baseline_median_latency_ms"] != 60.0 {
		t.Fatal(got, compare(confirm, b, false, false))
	}
	if summary := measureResult(confirm, b); summary["p95_latency_ms"] != 90.0 || len(summary["changes"].([]data)) != len(params) {
		t.Fatal(summary)
	}
	for _, bad := range []measurement{b, trial, run(3, 60, 85, params), run(3, 51, 91, params), run(3, 52, 80, data{"max_num_seqs": 9})} {
		if got := qualifiedAdoption(b, trial, bad, search); got != nil {
			t.Fatal("unconfirmed improvement", got)
		}
	}
	for name, value := range (data{"max_num_seqs": 65537, "max_num_batched_tokens": -1, "kv_cache_dtype": "unknown", "enable_prefix_caching": 1, "speculative_config": "custom", "gpu_devices": "1"}) {
		bad := data{name: value}
		if got := qualifiedAdoption(b, run(2, 50, 80, bad), run(3, 50, 80, bad), search); got != nil {
			t.Fatal(name, got)
		}
	}
}

func TestBaselineIdentityTracksPlacementAndEngineButIgnoresLiveUsage(t *testing.T) {
	state := data{"last_run_date": "2026-02-15", "last_run_window_revision": 2, "window_revision": 2}
	settings := baselineSettings(nil, &snapshot{ID: "replay", Count: 5})
	journal := data{"lane_config": data{"gpu_devices": "0", "vllm_config": data{"max_num_seqs": 8}}, "model": "demo", "provider_id": 10}
	gpu := data{"device_id": "GPU-a", "name": "fixture", "memory_total_mb": 16000}
	runtime := data{"version_checksum": "unknown", "service_version": "v1", "devices": data{"telemetry_available": true, "devices": []any{gpu}}}
	lane := data{"nightly_vllm_version": "v1", "nightly_engine_fingerprint": "engine"}
	fingerprint := func() string {
		t.Helper()
		value, err := baselineFingerprint(state, data{"series_key": "s"}, settings, journal, runtime, lane)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	initial := fingerprint()
	gpu["memory_free_mb"] = 10
	if initial == "" || fingerprint() != initial {
		t.Fatal("volatile memory changed the baseline")
	}
	lane["effective_gpu_devices"] = "1"
	if v := fingerprint(); v == initial || v == "" {
		t.Fatal("placement changed without invalidating the baseline")
	}
	lane["occupied_gpu_devices"] = "0"
	if fingerprint() != initial {
		t.Fatal("effective rather than occupied placement was used")
	}
	lane["nightly_engine_fingerprint"] = "changed"
	if fingerprint() == initial {
		t.Fatal("engine change ignored")
	}
	delete(gpu, "device_id")
	if fingerprint() != "" {
		t.Fatal("hardware identity missing")
	}
}
