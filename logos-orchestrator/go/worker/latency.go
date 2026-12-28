package worker

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"

	"github.com/lib/pq"
)

type latencyKey struct {
	model    string
	provider int64
	metric   string
}
type latencyValue struct {
	seconds float64
	count   int64
}
type laneProcess struct{ model, lane, pid string }
type laneHistory struct {
	cold, wake, prefill, tokens, completed float64
	tpot, e2e                              telemetry
}
type measuredLatency struct {
	latencyKey
	seconds float64
}
type LatencyObservation struct {
	Model, Metric string
	Provider      int64
	Seconds       float64
	Count         int64
}

func (r *Registry) LoadLatency(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "SELECT model_name,provider_id,tier,ewma_value,n FROM latency_observations")
	if err != nil {
		return err
	}
	defer rows.Close()
	values := map[latencyKey]latencyValue{}
	for rows.Next() {
		var k latencyKey
		var v latencyValue
		if err := rows.Scan(&k.model, &k.provider, &k.metric, &v.seconds, &v.count); err != nil {
			return err
		}
		if v.seconds > 0 && !math.IsInf(v.seconds, 0) && v.count > 0 {
			values[k] = v
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.latencyDB, r.latency = db, values
	return nil
}

func (r *Registry) LatencySnapshot() []LatencyObservation {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]LatencyObservation, 0, len(r.latency))
	for k, v := range r.latency {
		out = append(out, LatencyObservation{k.model, k.metric, k.provider, v.seconds, v.count})
	}
	return out
}

func validHistogram(h telemetry) bool {
	if h["+Inf"] == nil {
		return false
	}
	type bucket struct{ bound, count float64 }
	v := make([]bucket, 0, len(h))
	for label, raw := range h {
		bound, err := strconv.ParseFloat(label, 64)
		count, errCount := strconv.ParseFloat(fmt.Sprint(raw), 64)
		if err != nil || math.IsNaN(bound) || bound < 0 || math.IsInf(bound, 0) && label != "+Inf" || errCount != nil || math.IsNaN(count) || math.IsInf(count, 0) || count < 0 {
			return false
		}
		v = append(v, bucket{bound, count})
	}
	slices.SortFunc(v, func(a, b bucket) int { return cmp.Compare(a.bound, b.bound) })
	for i := 1; i < len(v); i++ {
		if v[i].count < v[i-1].count {
			return false
		}
	}
	return true
}
func intervalMedian(previous *telemetry, current telemetry) float64 {
	if !validHistogram(current) {
		return 0
	}
	delta := current
	if len(*previous) == len(current) && num(current["+Inf"]) >= num((*previous)["+Inf"]) {
		delta = maps.Clone(current)
		for k, v := range current {
			if _, ok := (*previous)[k]; !ok {
				delta = current
				break
			}
			delta[k] = num(v) - num((*previous)[k])
		}
		if !validHistogram(delta) {
			return 0
		}
	}
	*previous = current
	return num(bucketQuantile(delta, .5))
}

func (r *Registry) observeLatencies(ctx context.Context, s *session, rt telemetry) error {
	if r.latencyDB == nil {
		return nil
	}
	history := map[laneProcess]laneHistory{}
	var observations []measuredLatency
	for _, l := range asPairs(rt["lanes"]) {
		model, _ := l["model"].(string)
		if model == "" {
			continue
		}
		lane, _ := l["lane_id"].(string)
		key := laneProcess{model, lane, fmt.Sprint(section(l, "process")["pid"])}
		prev := s.laneHistory[key]
		add := func(metric string, seconds float64) {
			if seconds > 0 && !math.IsInf(seconds, 0) {
				observations = append(observations, measuredLatency{latencyKey{model, s.Provider, metric}, seconds})
			}
		}
		if n := num(l["last_cold_load_s"]); n >= .1 && n != prev.cold {
			add("cold", n)
			prev.cold = n
		}
		if n := num(l["last_wake_from_sleep_s"]); n >= .1 && n != prev.wake {
			add("sleeping", n)
			prev.wake = n
		}
		m := section(l, "backend_metrics")
		add("ttft", intervalMedian(&prev.tpot, section(m, "tpot_histogram")))
		add("e2e", intervalMedian(&prev.e2e, section(m, "e2e_latency_histogram")))
		seconds, tokens, completed := num(m["last_prefill_s"]), num(m["last_prefill_tokens"]), num(section(m, "ttft_histogram")["+Inf"])
		if seconds > 0 && tokens > 0 && (seconds != prev.prefill || tokens != prev.tokens || completed != prev.completed) {
			add("prefill_per_token", seconds/tokens)
			prev.prefill, prev.tokens, prev.completed = seconds, tokens, completed
		}
		history[key] = prev
	}
	if len(observations) == 0 {
		s.laneHistory = history
		return nil
	}
	tx, err := r.latencyDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	values := map[latencyKey]latencyValue{}
	for _, obs := range observations {
		var v latencyValue
		err = tx.QueryRowContext(ctx, `INSERT INTO latency_observations(model_name,provider_id,tier,ewma_value) VALUES($1,$2,$3,$4)
		ON CONFLICT(model_name,provider_id,tier) DO UPDATE SET ewma_value=.8*latency_observations.ewma_value+.2*excluded.ewma_value,n=latency_observations.n+1,updated_at=now() RETURNING ewma_value,n`, obs.model, obs.provider, obs.metric, obs.seconds).Scan(&v.seconds, &v.count)
		if err != nil {
			return err
		}
		values[obs.latencyKey] = v
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	r.mu.Lock()
	for k, v := range values {
		if v.count >= r.latency[k].count {
			r.latency[k] = v
		}
	}
	r.mu.Unlock()
	s.laneHistory = history
	return nil
}

func (r *Registry) applyLearned(state Readiness, provider int64, model string, prompt int) Readiness {
	value := func(metric string) float64 { return r.latency[latencyKey{model, provider, metric}].seconds }
	if cost := value(state.Tier); cost > 0 && state.Overhead > 0 {
		state.Overhead, state.Reclaim = cost, 0
	} else if cost := value("cold"); cost > 0 && state.Tier == "cold_reclaim" {
		state.Overhead = cost
	} else if cost := value("sleeping"); cost > 0 && state.Tier == "sleeping_reclaim" {
		state.Overhead = cost
	}
	state.Learned = value("ttft")
	state.Prefill = float64(max(0, prompt)) * value("prefill_per_token")
	state.Seconds = state.Overhead + state.Queue + state.Reclaim + state.Learned + state.Prefill
	return state
}

func (r *Registry) ProviderLabels(ctx context.Context, ids []int64) map[int64]string {
	names := map[int64]string{}
	if r.latencyDB == nil || len(ids) == 0 {
		return names
	}
	rows, err := r.latencyDB.QueryContext(ctx, "SELECT id,name FROM providers WHERE id=ANY($1)", pq.Array(ids))
	if err != nil {
		return names
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var name string
		if rows.Scan(&id, &name) == nil && name != "" {
			names[id] = name
		}
	}
	return names
}
