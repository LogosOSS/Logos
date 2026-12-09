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
