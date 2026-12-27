package monitoring

import (
	"math"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"logos.local/orchestrator/worker"
)

type scheduling struct {
	classification, candidates           prometheus.Histogram
	decisions, tier, unavailable, latent *prometheus.CounterVec
	rerouted                             prometheus.Counter
	accuracy, components                 *prometheus.HistogramVec
}

func (m *Metrics) registerScheduling() {
	hist := func(name, help string, bins []float64) prometheus.Histogram {
		v := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "logos_" + name, Help: help, Buckets: bins})
		m.registry.MustRegister(v)
		return v
	}
	count := func(name, help string, labels ...string) *prometheus.CounterVec {
		v := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "logos_" + name, Help: help}, labels)
		m.registry.MustRegister(v)
		return v
	}
	m.classification = hist("classification_duration_seconds", "Time spent ranking candidate models", []float64{.001, .005, .01, .025, .05, .1, .25, .5, 1})
	m.candidates = hist("classification_candidates", "Number of candidate models returned by classification", []float64{0, 1, 2, 3, 5, 10, 20})
	m.decisions = count("scheduling_decisions_total", "Scheduling outcomes", "result")
	m.tier = count("scheduling_tier_total", "Selected scheduling tier", "model", "provider", "tier")
	m.unavailable = count("scheduling_unavailable_total", "Deployments without an eligible worker lane", "model", "provider")
	m.latent = count("demand_latent_total", "Classified models displaced by a more readily available deployment", "model")
	m.rerouted = prometheus.NewCounter(prometheus.CounterOpts{Name: "logos_ettft_rerouted_outcomes_total", Help: "First-token outcomes observed on a different provider than the scheduling estimate"})
	m.accuracy = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "logos_ettft_accuracy_seconds", Help: "Absolute error of the first-token estimate", Buckets: []float64{.1, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200, 1800, 3600, 7200}}, []string{"provider", "tier"})
	m.components = prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: "logos_ettft_components_seconds", Help: "Time attributed to each phase of the first-token estimate", Buckets: []float64{.001, .01, .1, .5, 1, 2.5, 5, 10, 30, 60, 120}}, []string{"component", "model", "provider", "tier"})
	m.registry.MustRegister(m.rerouted, m.accuracy, m.components)
}
func (m *Metrics) Classified(start time.Time, n int) {
	if m != nil {
		m.classification.Observe(time.Since(start).Seconds())
		m.candidates.Observe(float64(n))
	}
}
func (m *Metrics) SchedulingDecision(outcome string) {
	if m != nil {
		m.decisions.WithLabelValues(outcome).Inc()
	}
}
func (m *Metrics) Unavailable(model, provider string) {
	if m != nil {
		m.unavailable.WithLabelValues(model, provider).Inc()
	}
}
func (m *Metrics) LatentDemand(model string) {
	if m != nil {
		m.latent.WithLabelValues(model).Inc()
	}
}
func (m *Metrics) Prediction(model, provider string, r worker.Readiness) {
	if m == nil || r.Tier == "" {
		return
	}
	m.tier.WithLabelValues(model, provider, r.Tier).Inc()
	for component, value := range map[string]float64{"queue_wait": r.Queue, "state_overhead": r.Overhead, "learned_ttft": r.Learned, "prefill": r.Prefill, "reclaim_overhead": r.Reclaim} {
		m.components.WithLabelValues(component, model, provider, r.Tier).Observe(value)
	}
}
func (m *Metrics) FirstContent(provider string, r worker.Readiness, elapsed time.Duration, rerouted bool) {
	if m == nil {
		return
	}
	if rerouted {
		m.rerouted.Inc()
		return
	}
	if r.Tier != "" && elapsed >= 0 {
		m.accuracy.WithLabelValues(provider, r.Tier).Observe(math.Abs(r.Seconds - elapsed.Seconds()))
	}
}
