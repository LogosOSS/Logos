package nightly

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"logos.local/orchestrator/worker"
)

func TestNightlyOperatorSummary(t *testing.T) {
	for _, tc := range []struct {
		status  string
		details data
		title   string
		phrases []string
	}{
		{"adoption_failed", data{"parameters": data{"enable_prefix_caching": true, "max_num_seqs": 8, "speculative_config": ngram}, "reason": "Worker restarted.", "baseline_throughput": 20, "throughput": 25}, "adoption failed", []string{"Prefix caching on", "Max sequences 8", "N-gram", "Worker restarted.", "+25.0%"}},
		{"adoption_failed", data{"selection_policy": selectionPolicy, "parameters": data{"enable_prefix_caching": false}}, "adoption failed", []string{"Prefix caching off", "Latency unavailable"}},
		{"interrupted_recovered", data{"interruption_reason": "Reservation ended.", "recovery_resumes": 2, "recovery_retry_limit_reached": true}, "interrupted", []string{"configuration recovered", "Last interruption: Reservation ended.", "after recovery: 2.", "retry limit"}},
		{"capacity_deferred", data{}, "deferred", []string{"pending GPU capacity", "Production settings restored."}},
		{"completed", data{"production_adoption": data{"benchmark_id": 7}, "baseline_throughput": 100, "throughput": 120, "changes": []any{
			data{"parameter": "enable_prefix_caching", "before": false, "after": true},
			data{"parameter": "max_num_seqs", "after": 16},
			data{"parameter": "speculative_config", "before": nil, "after": qwenMTP},
		}}, "finished", []string{"confirmed configuration", "+20.0%", "Disabled → Enabled", "auto → 16", "Off → MTP"}},
		{"completed", data{"selection_policy": selectionPolicy, "baseline_median_latency_ms": 12, "median_latency_ms": 10, "baseline_p95_latency_ms": 18, "p95_latency_ms": 14}, "finished", []string{"Median 12 → 10 ms", "p95 18 → 14 ms", "No parameter changes."}},
	} {
		t.Run(tc.status, func(t *testing.T) {
			p := tc.details
			p["status"], p["benchmark_id"], p["baseline_id"], p["provider_name"] = tc.status, 7, 5, "fixture"
			title, body := notificationText(p)
			if !strings.Contains(title, tc.title) {
				t.Fatal(title)
			}
			for _, want := range tc.phrases {
				if !strings.Contains(body, want) {
					t.Errorf("missing %q in %q", want, body)
				}
			}
		})
	}
}

func TestFailedAdoptionPersistsOneRetryableNotification(t *testing.T) {
	db := isolatedDB(t)
	_, err := db.Exec(`ALTER TABLE providers ADD COLUMN name text DEFAULT 'fixture';
 CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb,created_at timestamptz DEFAULT now(),delivered_at timestamptz)`)
	if err != nil {
		t.Fatal(err)
	}
	a := API{DB: db, Secret: "fixture"}
	ctx := t.Context()
	event := data{"benchmark_id": 7, "status": "adoption_failed", "reason": "No acknowledgement"}
	ok, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		owned, e := a.withPair(ctx, 39, func(lock *sql.Conn) error {
			x := execution{api: &a, cluster: cluster, lock: lock, pair: 39, journal: data{"provider_id": 28}, report: []data{event}}
			if e := x.failedAdoption(ctx, event); e != nil {
				return e
			}
			return x.failedAdoption(ctx, event)
		})
		if !owned {
			t.Error("could not secure pair lease")
		}
		return e
	})
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	var count atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/internal/notifications" || r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Idempotency-Key") != "nightly-adoption-failed:39:7" {
			t.Error("wrong delivery envelope")
		}
		var body data
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["type"] != "benchmark_result_ready" || sub(body, "payload", "model_id") != float64(7) || sub(arr(body["targets"])[0], "role") != "logos_admin" {
			t.Error(body, err)
		}
		if count.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer peer.Close()
	t.Setenv("LOGOS_WEBSERVICE_URL", peer.URL)
	for i, want := range []int{1, 0, 0} {
		if err := a.deliver(ctx); err != nil {
			t.Fatal(err)
		}
		var pending int
		if err := db.QueryRow("SELECT count(*) FROM benchmark_completion_events WHERE delivered_at IS NULL").Scan(&pending); err != nil || pending != want {
			t.Fatal(i, pending, err)
		}
	}
	if count.Load() != 2 {
		t.Fatal(count.Load())
	}
}

func TestActiveTrialFencesSessionAndShowsOnlyChangedParameters(t *testing.T) {
	db := isolatedDB(t)
	_, err := db.Exec(`CREATE TABLE jobs(id int, environment text,status text,request_payload jsonb);
 INSERT INTO jobs VALUES (9,'model-provider-benchmark','running',
 '{"provider_id":28,"model_provider_id":39,"provider_session_id":"current","nightly":true,"serving_overrides":{"max_num_seqs":16,"enable_prefix_caching":true,"kv_cache_dtype":"fp8","speculative_config":"custom"}}');
 UPDATE nightly_benchmarks SET enabled=true,status='running',report='[{"kind":"confirmation","baseline_id":45}]',
 recovery='{"provider_id":28,"vllm_config":{"max_num_seqs":8,"enable_prefix_caching":false,"kv_cache_dtype":"fp8_e4m3"}}'`)
	if err != nil {
		t.Fatal(err)
	}
	a := API{DB: db}
	read := func(session string) data {
		t.Helper()
		row, err := a.activeTrial(t.Context(), target{Pair: 39, Provider: 28}, worker.Snapshot{ID: session}, 9)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	if read("stale") != nil {
		t.Fatal("exposed another session's trial")
	}
	trial := read("current")
	if trial["baseline_id"] != int64(45) || len(trial["changes"].([]data)) != 2 || trial["changes"].([]data)[0]["parameter"] != "max_num_seqs" || trial["changes"].([]data)[1]["parameter"] != "enable_prefix_caching" {
		t.Fatal(trial)
	}
	if _, err := db.Exec(`UPDATE jobs SET request_payload=request_payload || '{"recovery_fenced":true}'::jsonb`); err != nil {
		t.Fatal(err)
	}
	if read("current") != nil {
		t.Fatal("exposed a fenced trial")
	}
}
