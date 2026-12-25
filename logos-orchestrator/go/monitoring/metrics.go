package monitoring

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strconv"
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
	scheduling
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
	m.registerScheduling()
	workers.RegisterSchedulerMetrics(m.registry)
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
	gauge := func(name, help string, value float64, labels ...string) {
		if families[name] == nil {
			families[name] = &dto.MetricFamily{Name: proto.String(name), Help: proto.String(help), Type: dto.MetricType_GAUGE.Enum()}
		}
		metric := &dto.Metric{Gauge: &dto.Gauge{Value: proto.Float64(value)}}
		for i := 0; i < len(labels); i += 2 {
			metric.Label = append(metric.Label, &dto.LabelPair{Name: proto.String(labels[i]), Value: proto.String(labels[i+1])})
		}
		families[name].Metric = append(families[name].Metric, metric)
	}
	gauge("logos_queue_depth", "Current total queue depth across all providers", float64(queue))
	gauge("logos_worker_nodes_connected", "Number of connected worker nodes", float64(len(workers)))
	lanes := map[string]int{}
	for _, d := range m.workers.DemandSnapshot() {
		gauge("logos_demand_score", "Current decaying demand score", d.Score, "model", d.Model)
		gauge("logos_demand_raw_count", "Observed request and latent demand signals", float64(d.Count), "model", d.Model)
	}
	latencies := m.workers.LatencySnapshot()
	ids := map[int64]bool{}
	for _, l := range latencies {
		ids[l.Provider] = true
	}
	for _, s := range workers {
		ids[s.Provider] = true
	}
	names := m.workers.ProviderLabels(r.Context(), slices.Collect(maps.Keys(ids)))
	label := func(id int64) string {
		if name := names[id]; name != "" {
			return name
		}
		return strconv.FormatInt(id, 10)
	}
	for _, l := range latencies {
		metric := l.Metric
		if metric == "prefill_per_token" {
			metric = "prefill_s_per_token"
		}
		labels := []string{"model", l.Model, "provider", label(l.Provider), "metric", metric}
		gauge("logos_latency_store_learned_seconds", "Learned mean latency per model and provider", l.Seconds, labels...)
		gauge("logos_latency_store_observation_count", "Number of observations used for the learned latency", float64(l.Count), labels...)
	}
	var used, free float64
	for _, s := range workers {
		signals := engineSignals(s)
		used += signals.used
		free += signals.free
		for state, n := range signals.states {
			lanes[state] += n
		}
		for model, rates := range signals.rates {
			if rates.prefixN > 0 {
				gauge("logos_prefix_cache_hit_rate", "Prefix-cache hit rate across a model's lanes", rates.prefixSum/float64(rates.prefixN), "model", model, "provider", label(s.Provider))
			}
			if rates.drafted > 0 {
				gauge("logos_mtp_acceptance_rate", "Accepted fraction of speculative draft tokens", rates.accepted/rates.drafted, "model", model, "provider", label(s.Provider))
			}
		}
		mergeWorker(families, s.ID, s.Text)
	}
	for _, k := range slices.Sorted(maps.Keys(lanes)) {
		gauge("logos_worker_lanes_by_state", "Number of worker lanes in each state", float64(lanes[k]), "state", k)
	}
	gauge("logos_worker_vram_used_mb", "Effective used VRAM across connected workers", used)
	gauge("logos_worker_vram_free_mb", "Free VRAM across connected workers", free)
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
			gauge("logos_cloud_provider_up", "Cloud provider availability observed by the gateway", value, "provider", k)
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

type engineRate struct {
	prefixSum, accepted, drafted float64
	prefixN                      int
}
type engineStats struct {
	used, free float64
	states     map[string]int
	rates      map[string]engineRate
}

type gpuMemory struct {
	used, free, total float64
}

func readGPUMemory(s worker.WorkerMetrics) gpuMemory {
	var devices struct {
		Used  *float64 `json:"used_memory_mb"`
		Free  *float64 `json:"free_memory_mb"`
		Total float64  `json:"total_memory_mb"`
	}
	var capacity struct {
		Free      *float64 `json:"free_memory_mb"`
		Effective float64  `json:"total_effective_vram_mb"`
	}
	devicesErr := json.Unmarshal(s.Runtime["devices"], &devices)
	capacityErr := json.Unmarshal(s.Runtime["capacity"], &capacity)
	free := devices.Free
	if free == nil {
		free = capacity.Free
	}
	var out gpuMemory
	if free != nil {
		out.free = *free
	}
	out.used = max(0, devices.Total-out.free)
	if devices.Used != nil {
		out.used = *devices.Used
	} else if devices.Total <= 0 {
		out.used = capacity.Effective
	}
	// Do not infer the physical total from used + free. The worker may
	// exclude reserved memory from both values.
	hasFree := devices.Free != nil || (capacityErr == nil && capacity.Free != nil)
	if devicesErr == nil && (devices.Used != nil || hasFree) {
		out.total = devices.Total
	}
	return out
}

func engineSignals(s worker.WorkerMetrics) engineStats {
	gpu := readGPUMemory(s)
	out := engineStats{used: gpu.used, free: gpu.free, states: map[string]int{}, rates: map[string]engineRate{}}
	var lanes []struct {
		State   string `json:"runtime_state"`
		Model   string `json:"model"`
		Metrics struct {
			Prefix   *float64 `json:"prefix_cache_hit_rate"`
			Drafted  float64  `json:"mtp_draft_tokens_total"`
			Accepted float64  `json:"mtp_accepted_tokens_total"`
		} `json:"backend_metrics"`
	}
	_ = json.Unmarshal(s.Runtime["lanes"], &lanes)
	for _, l := range lanes {
		state := l.State
		if state == "" {
			state = "unknown"
		}
		out.states[state]++
		if l.Model == "" {
			continue
		}
		r := out.rates[l.Model]
		if l.Metrics.Prefix != nil {
			r.prefixSum += *l.Metrics.Prefix
			r.prefixN++
		}
		r.drafted += l.Metrics.Drafted
		r.accepted += l.Metrics.Accepted
		out.rates[l.Model] = r
	}
	return out
}
