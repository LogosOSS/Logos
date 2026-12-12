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
