package worker

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// SchedulerMetrics observes events at the point where a booking, dispatch or
// worker command takes effect. Each registry belongs to one orchestrator.
type SchedulerMetrics struct {
	holds, prefix, cancellation, actions *prometheus.CounterVec
	wait, cycle, switchGap               prometheus.Histogram
	switches                             prometheus.Counter
}

func (r *Registry) RegisterSchedulerMetrics(reg prometheus.Registerer) {
	counter := func(name, help, label string) *prometheus.CounterVec {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "logos_" + name, Help: help}, []string{label})
		reg.MustRegister(c)
		return c
	}
	hist := func(name, help string, bins []float64) prometheus.Histogram {
		h := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "logos_" + name, Help: help, Buckets: bins})
		reg.MustRegister(h)
		return h
	}
	m := &SchedulerMetrics{
		holds:        counter("admission_holds_total", "Requests held until worker capacity is available", "reason"),
		prefix:       counter("prefix_affinity_total", "Prefix-cache lookups and scheduler outcomes", "result"),
		cancellation: counter("worker_cancellations_total", "Worker cancellation outcomes", "result"),
		actions:      counter("capacity_planner_actions_total", "Confirmed capacity planner actions", "action"),
		wait:         hist("admission_hold_duration_seconds", "Time held in the scheduler before dispatch", []float64{.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200}),
		cycle:        hist("capacity_planner_cycle_duration_seconds", "Wall time for a capacity planner evaluation", []float64{.01, .05, .1, .25, .5, 1, 2.5, 5}),
		switchGap:    hist("capacity_planner_switch_gap_seconds", "Time between confirmed model switches on a provider", []float64{1, 2, 5, 10, 20, 30, 60, 120, 300}),
		switches:     prometheus.NewCounter(prometheus.CounterOpts{Name: "logos_capacity_planner_switches_total", Help: "Confirmed switches to a different resident model"}),
	}
	reg.MustRegister(m.switches)
	r.metrics = m
}

func (r *Registry) recordPrefix(keys []prefixBlock, preferred, booked int64) {
	if r.metrics == nil || len(keys) == 0 {
		return
	}
	result := "miss"
	if preferred != 0 {
		result = "hit"
		outcome := "diverted"
		if booked == preferred {
			outcome = "honored"
		}
		if booked != 0 {
			r.metrics.prefix.WithLabelValues(outcome).Inc()
		}
	}
	r.metrics.prefix.WithLabelValues(result).Inc()
}

func (r *Registry) recordLoad(s *session, model, action string) {
	if r.metrics == nil {
		return
	}
	r.metrics.actions.WithLabelValues(action).Inc()
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if s.residencyMetricModel != "" && s.residencyMetricModel != model {
		r.metrics.switches.Inc()
		if !s.lastModelSwitch.IsZero() {
			r.metrics.switchGap.Observe(now.Sub(s.lastModelSwitch).Seconds())
		}
		s.lastModelSwitch = now
	}
	s.residencyMetricModel = model
}

type DemandObservation struct {
	Model string
	Score float64
	Count uint64
}

func (r *Registry) DemandSnapshot() []DemandObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	rows := make([]DemandObservation, 0, len(r.demand))
	now := time.Now()
	for name, d := range r.demand {
		rows = append(rows, DemandObservation{name, d.value(now, r.planner.cycle), d.count})
	}
	return rows
}
