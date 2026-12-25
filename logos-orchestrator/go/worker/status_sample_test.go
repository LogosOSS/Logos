package worker

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"logos.local/orchestrator/internal/testdb"
)

func TestPersistWorkerRuntimeSample(t *testing.T) {
	db, _ := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE provider_snapshots(provider_id int,snapshot_ts timestamptz,total_models_loaded int,total_vram_used_bytes bigint,total_memory_bytes bigint,free_memory_bytes bigint,loaded_models jsonb,snapshot_source text,runtime_payload jsonb,scheduler_signals jsonb,poll_success boolean)`)
	if err != nil {
		t.Fatal(err)
	}
	r := Registry{CalibrationDB: db}
	s := session{Snapshot: Snapshot{Provider: 17}}
	var raw map[string]json.RawMessage
	err = json.Unmarshal([]byte(`{"timestamp":"2026-02-01T10:00:00Z","devices":{"telemetry_available":true,"total_memory_mb":64,"used_memory_mb":48,"free_memory_mb":16,"devices":[{"device_id":"0","health":"ok","extra":{"index":0}}]},"host_memory":{"used_mb":32},"disk":{"source":"statvfs","total_mb":80,"free_mb":40},"model_profiles":{"fixture":{"calibration_max_model_len":8192}},"lanes":[
	{"lane_id":"one","model":"fixture","runtime_state":"running","context_length":4096,"active_requests":2,"loaded_models":[{"name":"fixture","size_vram":8}],"lane_config":{"vllm_config":{"kv_cache_memory_bytes":"1.5G"}},"backend_metrics":{"ttft_histogram":{"1":9,"2":10,"+Inf":10},"prefix_cache_hit_rate":0.8,"mtp_draft_tokens_total":100,"mtp_accepted_tokens_total":60}},
	{"lane_id":"two","model":"fixture","runtime_state":"sleeping","active_requests":0,"loaded_models":[{"name":"fixture","size_vram":16}],"backend_metrics":{"ttft_histogram":{"1":9,"2":10,"+Inf":10},"prefix_cache_hit_rate":0.4,"mtp_draft_tokens_total":20,"mtp_accepted_tokens_total":12}}
	]}`), &raw)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.persistSample(t.Context(), &s, raw); err != nil {
			t.Fatal(err)
		}
	}
	var total, used, free int64
	var count, copies int
	var ok bool
	var data []byte
	err = db.QueryRow(`SELECT count(*) OVER(),total_models_loaded,total_memory_bytes,total_vram_used_bytes,free_memory_bytes,
	poll_success AND snapshot_source='logosnode-runtime' AND NOT runtime_payload?'model_profiles' AND snapshot_ts='2026-02-01T10:00:00Z' AND loaded_models->0->>'size_vram'='16',scheduler_signals
	FROM provider_snapshots WHERE provider_id=17`).Scan(&copies, &count, &total, &used, &free, &ok, &data)
	if err != nil || !ok || copies != 1 || count != 1 || total != 64<<20 || used != 48<<20 || free != 16<<20 {
		t.Fatal(copies, count, total, used, free, ok, err)
	}
	var signals telemetry
	if err := json.Unmarshal(data, &signals); err != nil {
		t.Fatal(err)
	}
	model := section(section(signals, "models"), "fixture")
	first := section(section(signals, "lanes"), "one")
	provider := section(signals, "provider")
	for _, test := range []struct {
		row  telemetry
		key  string
		want float64
	}{
		{model, "ttft_p95_seconds", 1.5}, {model, "prefix_cache_hit_rate_avg", .6}, {model, "mtp_acceptance_rate_avg", .6}, {model, "active_requests", 2}, {model, "sleeping_lane_count", 1}, {model, "lane_count", 2},
		{first, "max_model_len", 8192}, {first, "kv_cache_bytes_per_gpu", 1.5 * (1 << 30)}, {provider, "device_count", 1}, {provider, "disk_free_mb", 40}, {provider, "host_ram_used_mb", 32},
	} {
		if got := num(test.row[test.key]); got < test.want-1e-8 || got > test.want+1e-8 {
			t.Errorf("%s = %v; want %v", test.key, got, test.want)
		}
	}
	s.lastSample = time.Now().Add(-6 * time.Second)
	if err := r.persistSample(t.Context(), &s, raw); err != nil {
		t.Fatal(err)
	}
	if err := r.persistSample(t.Context(), &s, map[string]json.RawMessage{"devices": json.RawMessage(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT count(*) FROM provider_snapshots").Scan(&copies); err != nil || copies != 2 {
		t.Fatal(copies, err)
	}
}

func TestRuntimeSampleHandlesUnknownTelemetry(t *testing.T) {
	for _, test := range []struct {
		hist telemetry
		want any
	}{
		{nil, nil}, {telemetry{"+Inf": 2}, nil}, {telemetry{"1": 1, "+Inf": 2}, 1.}, {telemetry{"0.5": 0}, nil},
	} {
		if got := p95Bucket(test.hist); got != test.want {
			t.Fatal(test.hist, got)
		}
	}
	for _, tc := range []struct {
		v any
		n int64
	}{{"1k", 1000}, {"1K", 1024}, {"1M", 1 << 20}, {"2m", 2000000}, {"3g", 3000000000}, {"", 0}, {16, 16}} {
		if got := sampleCacheBytes(tc.v); got != tc.n {
			t.Fatal(tc, got)
		}
	}
}

func TestLearnedLatencySurvivesRestartAndCountsOnlyNewSamples(t *testing.T) {
	db, _ := testdb.Open(t)
	if _, err := db.Exec("CREATE TABLE latency_observations (LIKE public.latency_observations INCLUDING ALL)"); err != nil {
		t.Fatal(err)
	}
	r := NewRegistry(time.Minute)
	if err := r.LoadLatency(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	s := session{Snapshot: Snapshot{Provider: 17}}
	hist := func(one, total int) telemetry { return telemetry{"1": one, "3": total, "+Inf": total} }
	sample := func(histogram telemetry) telemetry {
		return telemetry{"lanes": []any{telemetry{"model": "fixture", "lane_id": "warm", "process": telemetry{"pid": 8}, "last_cold_load_s": 18.,
			"backend_metrics": telemetry{"tpot_histogram": histogram, "e2e_latency_histogram": hist(0, 4), "last_prefill_s": 2., "last_prefill_tokens": 100., "ttft_histogram": hist(2, 4)}}}}
	}
	for _, h := range []telemetry{hist(4, 4), hist(4, 4), hist(2, 5), hist(4, 8)} {
		if err := r.observeLatencies(t.Context(), &s, sample(h)); err != nil {
			t.Fatal(err)
		}
	}
	other := NewRegistry(time.Minute)
	if err := other.LoadLatency(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if len(other.LatencySnapshot()) != 4 {
		t.Fatal(other.LatencySnapshot())
	}
	learned := other.latency[latencyKey{"fixture", 17, "ttft"}]
	if learned.count != 2 || math.Abs(learned.seconds-.8) > 1e-8 {
		t.Fatal(learned)
	}
	estimate := other.applyLearned(Readiness{Tier: "cold", Overhead: 45, Queue: 1}, 17, "fixture", 100)
	if math.Abs(estimate.Seconds-21.8) > 1e-8 || estimate.Overhead != 18 || estimate.Prefill != 2 {
		t.Fatal(estimate)
	}
	if got := other.applyLearned(Readiness{Tier: "cold", Overhead: 45}, 17, "different", 100); got.Seconds != 45 {
		t.Fatal(got)
	}
}
