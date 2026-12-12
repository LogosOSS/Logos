package monitoring

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/worker"
)

func TestMetricsAccessAndRequestLifecycle(t *testing.T) {
	var providers = []gatewayclient.ProviderHealth{{Name: "fixture-cloud", State: "down"}}
	m := NewMetrics("fixture", worker.NewRegistry(time.Minute), func(context.Context) ([]gatewayclient.ProviderHealth, error) { return providers, nil })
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
	code, raw := scrape("fixture")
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
