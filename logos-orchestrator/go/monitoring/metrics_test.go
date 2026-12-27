package monitoring

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	dto "github.com/prometheus/client_model/go"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/worker"
)

func TestMetricsAccessAndRequestLifecycle(t *testing.T) {
	var providers = []gatewayclient.ProviderHealth{{Name: "fixture-cloud", State: "down"}}
	calls := 0
	m := NewMetrics("fixture", worker.NewRegistry(time.Minute), func(context.Context) ([]gatewayclient.ProviderHealth, error) {
		calls++
		return providers, nil
	})
	m.Begin()
	m.Scheduled("sample", "fixture-node", true)
	m.Finish("sample", "fixture-node", "success", time.Second, 4, 3, 1)
	scrape := func(key string) (int, string) {
		r := httptest.NewRequest("GET", "/metrics", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		m.scrape(w, r)
		return w.Code, w.Body.String()
	}
	if code, _ := scrape("wrong"); code != 401 {
		t.Fatal(code)
	}
	if calls != 0 {
		t.Fatal("unauthorized scrape contacted the gateway")
	}
	code, raw := scrape("fixture")
	if calls != 1 {
		t.Fatalf("got %d gateway calls for one authorized scrape", calls)
	}
	for _, line := range []string{`logos_requests_total{status="completed"} 1`, `logos_requests_in_flight 0`, `logos_prompt_tokens_total{model="sample",provider="fixture-node"} 4`, `logos_cloud_provider_up{provider="fixture-cloud"} 0`, `logos_request_duration_seconds_bucket`} {
		if code != 200 || !strings.Contains(raw, line) {
			t.Errorf("missing %s", line)
		}
	}
	providers = nil
	if _, raw = scrape("fixture"); strings.Contains(raw, "fixture-cloud") {
		t.Fatal("stale cloud availability")
	}
	m.secret = ""
	if code, _ := scrape(""); code != 403 {
		t.Fatal(code)
	}
}
func TestWorkerHistogramsKeepIndependentSamples(t *testing.T) {
	f := map[string]*dto.MetricFamily{}
	raw := "# TYPE vllm_latency histogram\nvllm_latency_bucket{le=\"1\",worker_id=\"reported\"} 2\nvllm_latency_bucket{le=\"+Inf\",worker_id=\"reported\"} 3\nvllm_latency_sum{worker_id=\"reported\"} 4\nvllm_latency_count{worker_id=\"reported\"} 3\nlogos_queue_depth 999\n"
	for _, id := range []string{"worker-a", "worker-b"} {
		mergeWorker(f, id, raw)
	}
	g := f["vllm_latency"]
	if len(f) != 1 || len(g.GetMetric()) != 2 {
		t.Fatal(f)
	}
	for i, m := range g.Metric {
		if len(m.Label) != 1 || m.Label[0].GetValue() != []string{"worker-a", "worker-b"}[i] || m.GetHistogram().GetSampleCount() != 3 {
			t.Fatal(m)
		}
	}
}

func TestPrometheusScrapeDistinguishesSchedulingEstimatesAndObservedFirstTokens(t *testing.T) {
	m := NewMetrics("fixture", worker.NewRegistry(time.Minute), func(context.Context) ([]gatewayclient.ProviderHealth, error) { return nil, nil })
	state := worker.Readiness{Tier: "warm", Seconds: 2.5, Queue: 1.5, Prefill: 1}
	m.Classified(time.Now(), 2)
	m.Unavailable("sample", "other")
	m.LatentDemand("alternate")
	m.SchedulingDecision("scheduled")
	m.Prediction("sample", "node", state)
	m.FirstContent("node", state, 3*time.Second, false)
	m.FirstContent("other", state, 4*time.Second, true)
	req := httptest.NewRequest("GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	response := httptest.NewRecorder()
	m.scrape(response, req)
	if response.Code != 200 {
		t.Fatal(response.Code)
	}
	for _, want := range []string{
		"logos_classification_candidates_sum 2", "logos_classification_duration_seconds_count 1",
		`logos_scheduling_tier_total{model="sample",provider="node",tier="warm"} 1`,
		`logos_scheduling_unavailable_total{model="sample",provider="other"} 1`,
		`logos_demand_latent_total{model="alternate"} 1`, `logos_scheduling_decisions_total{result="scheduled"} 1`,
		`logos_ettft_components_seconds_sum{component="queue_wait",model="sample",provider="node",tier="warm"} 1.5`,
		`logos_ettft_accuracy_seconds_sum{provider="node",tier="warm"} 0.5`,
		"logos_ettft_rerouted_outcomes_total 1",
	} {
		if !strings.Contains(response.Body.String(), want) {
			t.Error(want)
		}
	}
	if strings.Contains(response.Body.String(), `logos_ettft_accuracy_seconds_count{provider="other"`) {
		t.Fatal("rerouted token changed prediction accuracy")
	}
}

func TestEngineSignalsUseMeasuredMemoryAndAggregateReplicas(t *testing.T) {
	snapshot := worker.WorkerMetrics{Runtime: map[string]json.RawMessage{
		"devices":  json.RawMessage(`{"free_memory_mb":64,"total_memory_mb":256,"used_memory_mb":128}`),
		"capacity": json.RawMessage(`{"free_memory_mb":48,"total_effective_vram_mb":192}`),
		"lanes": json.RawMessage(`[{"runtime_state":"loaded","model":"small","backend_metrics":{"prefix_cache_hit_rate":0.5,"mtp_draft_tokens_total":20,"mtp_accepted_tokens_total":10}},
          {"runtime_state":"loaded","model":"small","backend_metrics":{"prefix_cache_hit_rate":0,"mtp_draft_tokens_total":4,"mtp_accepted_tokens_total":2}},
          {"runtime_state":"sleeping","model":"small"},{}]`),
	}}
	got := engineSignals(snapshot)
	if got.free != 64 || got.used != 128 || got.states["unknown"] != 1 || got.states["loaded"] != 2 || got.states["sleeping"] != 1 || len(got.rates) != 1 {
		t.Fatal(got)
	}
	rate := got.rates["small"]
	if rate.prefixN != 2 || rate.prefixSum != .5 || rate.drafted != 24 || rate.accepted != 12 {
		t.Fatal(rate)
	}
	delete(snapshot.Runtime, "devices")
	if fallback := engineSignals(snapshot); fallback.free != 48 || fallback.used != 192 {
		t.Fatal(fallback)
	}
}

func TestConnectedWorkerMetricsAppearInAuthenticatedScrape(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r := worker.NewRegistry(time.Minute)
	m := NewMetrics("fixture", r, func(context.Context) ([]gatewayclient.ProviderHealth, error) { return nil, nil })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		conn, err := websocket.Accept(w, q, nil)
		if err == nil {
			_ = r.Serve(ctx, conn, worker.Admission{Provider: 7, Worker: "fixture"})
		}
	}))
	defer server.Close()
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.CloseNow()
	for _, msg := range []string{
		`{"type":"hello","capabilities_models":["demo"]}`,
		`{"type":"status","runtime":{"devices":{"used_memory_mb":64,"free_memory_mb":192},"lanes":[{"model":"demo","lane_id":"main","runtime_state":"loaded","backend_metrics":{"prefix_cache_hit_rate":0.25,"mtp_draft_tokens_total":20,"mtp_accepted_tokens_total":10}}]}}`,
	} {
		if err := wsjson.Write(ctx, peer, json.RawMessage(msg)); err != nil {
			t.Fatal(err)
		}
	}
	for {
		if s, err := r.Snapshot(7); err == nil && s.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(ctx, "GET", "/metrics", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	m.scrape(w, req)
	for _, want := range []string{"logos_worker_nodes_connected 1", `logos_worker_lanes_by_state{state="loaded"} 1`, `logos_prefix_cache_hit_rate{model="demo",provider="7"} 0.25`, `logos_mtp_acceptance_rate{model="demo",provider="7"} 0.5`, "logos_worker_vram_free_mb 192"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Error("missing", want)
		}
	}
}
