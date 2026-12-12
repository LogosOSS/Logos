package monitoring

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"google.golang.org/protobuf/proto"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/worker"
)

type Metrics struct {
	registry                               *prometheus.Registry
	total, cold, prompt, generated, cached *prometheus.CounterVec
	duration, contextTokens                *prometheus.HistogramVec
	inflight                               prometheus.Gauge
	secret                                 string
	workers                                *worker.Registry
	cloud                                  func(context.Context) ([]gatewayclient.ProviderHealth, error)
}

func NewMetrics(secret string, workers *worker.Registry, cloud func(context.Context) ([]gatewayclient.ProviderHealth, error)) *Metrics {
	m := &Metrics{registry: prometheus.NewRegistry(), secret: secret, workers: workers, cloud: cloud}
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "logos_" + name, Help: help}, labels)
		m.registry.MustRegister(c)
		return c
	}
	m.total = counter("requests_total", "Total requests entering the pipeline", "status")
	m.cold = counter("cold_starts_total", "Number of requests served by a cold model", "model", "provider")
	m.prompt = counter("prompt_tokens_total", "Input tokens processed", "model", "provider")
	m.generated = counter("generation_tokens_total", "Output tokens produced", "model", "provider")
	m.cached = counter("cached_prompt_tokens_total", "Prompt tokens served from the prefix cache", "model", "provider")
	m.inflight = prometheus.NewGauge(prometheus.GaugeOpts{Name: "logos_requests_in_flight", Help: "Requests currently being processed"})
	m.duration = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "logos_request_duration_seconds", Help: "End-to-end request duration from enqueue to completion", Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600}}, []string{"model", "provider", "status"})
	m.contextTokens = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "logos_request_context_tokens", Help: "Context window used by a completed request", Buckets: []float64{256, 512, 1024, 2048, 4096, 8192, 16384, 32768, 65536, 131072, 262144, 524288}}, []string{"model"})
	m.registry.MustRegister(m.duration, m.contextTokens, m.inflight)
	return m
}

func (m *Metrics) Begin() {
	if m != nil {
		m.inflight.Inc()
		m.total.WithLabelValues("enqueued").Inc()
	}
}
func (m *Metrics) Scheduled(model, provider string, cold bool) {
	if m != nil {
		m.total.WithLabelValues("scheduled").Inc()
		if cold {
			m.cold.WithLabelValues(model, provider).Inc()
		}
	}
}
func (m *Metrics) Finish(model, provider, status string, elapsed time.Duration, prompt, output, cached int64) {
	if m == nil {
		return
	}
	m.inflight.Dec()
	outcome := status
	if status == "success" {
		outcome = "completed"
	}
	m.total.WithLabelValues(outcome).Inc()
	if model == "" || provider == "" {
		return
	}
	m.duration.WithLabelValues(model, provider, status).Observe(elapsed.Seconds())
	m.prompt.WithLabelValues(model, provider).Add(float64(max(0, prompt)))
	m.generated.WithLabelValues(model, provider).Add(float64(max(0, output)))
	m.cached.WithLabelValues(model, provider).Add(float64(max(0, cached)))
	if status == "success" {
		m.contextTokens.WithLabelValues(model).Observe(float64(max(0, prompt+output)))
	}
}

func (m *Metrics) Routes(mux *http.ServeMux) { mux.HandleFunc("GET /metrics", m.scrape) }
func (m *Metrics) scrape(w http.ResponseWriter, r *http.Request) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		h = strings.TrimSpace(h[7:])
	}
	if m.secret == "" || subtle.ConstantTimeCompare([]byte(h), []byte(m.secret)) != 1 {
		code, detail := 401, "Invalid or missing metrics API key"
		if m.secret == "" {
			code, detail = 403, "Metrics endpoint disabled (PROMETHEUS_API_KEY not configured)"
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]string{"detail": detail})
		return
	}
	groups, e := m.registry.Gather()
	if e != nil {
		http.Error(w, "Metrics unavailable", 500)
		return
	}
	families := map[string]*dto.MetricFamily{}
	for _, f := range groups {
		families[f.GetName()] = f
	}
	workers, queue := m.workers.MetricsSnapshot()
	gauge := func(name, help, k, v string, value float64) {
		if families[name] == nil {
			families[name] = &dto.MetricFamily{Name: proto.String(name), Help: proto.String(help), Type: dto.MetricType_GAUGE.Enum()}
		}
		metric := &dto.Metric{Gauge: &dto.Gauge{Value: proto.Float64(value)}}
		if k != "" {
			metric.Label = []*dto.LabelPair{{Name: proto.String(k), Value: proto.String(v)}}
		}
		families[name].Metric = append(families[name].Metric, metric)
	}
	gauge("logos_queue_depth", "Current total queue depth across all providers", "", "", float64(queue))
	gauge("logos_worker_nodes_connected", "Number of connected worker nodes", "", "", float64(len(workers)))
	lanes := map[string]int{}
	var used, free float64
	for _, s := range workers {
		var state []struct {
			State string `json:"runtime_state"`
		}
		_ = json.Unmarshal(s.Runtime["lanes"], &state)
		for _, l := range state {
			key := l.State
			if key == "" {
				key = "unknown"
			}
			lanes[key]++
		}
		var devices struct {
			Total float64 `json:"total_memory_mb"`
		}
		var capacity struct {
			Free float64 `json:"free_memory_mb"`
		}
		_ = json.Unmarshal(s.Runtime["devices"], &devices)
		_ = json.Unmarshal(s.Runtime["capacity"], &capacity)
		used += devices.Total - capacity.Free
		free += capacity.Free
		mergeWorker(families, s.ID, s.Text)
	}
	for _, k := range slices.Sorted(maps.Keys(lanes)) {
		gauge("logos_worker_lanes_by_state", "Number of worker lanes in each state", "state", k, float64(lanes[k]))
	}
	gauge("logos_worker_vram_used_mb", "Effective used VRAM across connected workers", "", "", used)
	gauge("logos_worker_vram_free_mb", "Free VRAM across connected workers", "", "", free)
	if providers, e := m.cloud(r.Context()); e == nil {
		values := map[string]bool{}
		for _, p := range providers {
			values[p.Name] = values[p.Name] || p.State == "down"
		}
		for _, k := range slices.Sorted(maps.Keys(values)) {
			value := 1.
			if values[k] {
				value = 0
			}
			gauge("logos_cloud_provider_up", "Cloud provider availability observed by the gateway", "provider", k, value)
		}
	}
	var buf bytes.Buffer
	for _, k := range slices.Sorted(maps.Keys(families)) {
		if _, err := expfmt.MetricFamilyToText(&buf, families[k]); err != nil {
			http.Error(w, "Metrics unavailable", 500)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func mergeWorker(families map[string]*dto.MetricFamily, id, raw string) {
	if raw == "" {
		return
	}
	parser := expfmt.NewTextParser(model.LegacyValidation)
	parsed, e := parser.TextToMetricFamilies(strings.NewReader(raw))
	if e != nil {
		return
	}
	for name, f := range parsed {
		if strings.HasPrefix(name, "logos_") {
			continue
		}
		for _, sample := range f.Metric {
			sample.Label = slices.DeleteFunc(sample.Label, func(p *dto.LabelPair) bool { return p.GetName() == "worker_id" })
			sample.Label = append(sample.Label, &dto.LabelPair{Name: proto.String("worker_id"), Value: proto.String(id)})
		}
		if old := families[name]; old == nil {
			families[name] = f
		} else if old.GetType() == f.GetType() {
			old.Metric = append(old.Metric, f.Metric...)
		}
	}
}
