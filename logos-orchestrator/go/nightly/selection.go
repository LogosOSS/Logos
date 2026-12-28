package nightly

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
)

const selectionPolicy = "end_to_end_latency_v1"

type measurement struct {
	ID            int64
	SampleSize    int `json:"sample_size"`
	Configuration data
	Metrics       data
	RecordedAt    string `json:"recorded_at"`
}

func sub(v any, path ...string) any {
	for _, key := range path {
		m, _ := v.(map[string]any)
		v = m[key]
	}
	return v
}
func obj(v any) data   { m, _ := v.(map[string]any); return m }
func str(v any) string { s, _ := v.(string); return s }
func number(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, e := n.Float64()
	return f, e == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}
func whole(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	i, e := n.Int64()
	return i, e == nil
}
func positive(v any) float64 {
	if f, ok := number(v); ok && f > 0 {
		return f
	}
	return 0
}
func optional(v float64) any {
	if v == 0 {
		return nil
	}
	return v
}
func decode(raw []byte, dst any) error {
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	return d.Decode(dst)
}
func (m measurement) complete() bool {
	totals := obj(m.Metrics["request_totals"])
	if m.SampleSize < 1 || len(totals) != 4 {
		return false
	}
	for k, expected := range map[string]int{"total": m.SampleSize, "successful": m.SampleSize, "errored": 0, "incomplete": 0} {
		n, ok := number(totals[k])
		if !ok || n != float64(expected) {
			return false
		}
	}
	return true
}
func (m measurement) rate() float64 {
	if !m.complete() {
		return 0
	}
	return positive(m.Metrics["aggregate_output_tokens_per_second"])
}
func (m measurement) latency(q string) float64 {
	for i, key := range []string{"request_latency_ms", "request_latency"} {
		v := sub(m.Metrics, key, "successful", "percentiles", q)
		if v != nil {
			n := positive(v)
			if i > 0 {
				n *= 1000
			}
			if math.IsInf(n, 0) {
				return 0
			}
			return n
		}
	}
	return 0
}

func p95Increase(before, after float64) string {
	return fmt.Sprintf("p95 request latency increased from %.6g to %.6g ms", before, after)
}

func latencyIssues(m, b measurement) []string {
	issues := []string{}
	bm, cm := b.latency("p50"), m.latency("p50")
	bt, ct := b.latency("p95"), m.latency("p95")
	if bm == 0 || cm == 0 {
		issues = append(issues, "Comparable median request latency is missing")
	} else if m.ID != b.ID && cm >= bm {
		issues = append(issues, "Median request latency did not improve")
	}
	switch {
	case bt == 0 || ct == 0:
		issues = append(issues, "Comparable p95 request latency is missing")
	case bm > bt || cm > ct:
		issues = append(issues, "Request latency percentiles are inconsistent")
	case ct > bt:
		issues = append(issues, p95Increase(bt, ct))
	}
	return issues
}

type measuredSample struct {
	check          data
	hasCheck       bool
	id             any
	tokens         float64
	reason, native any
	budget         int64
}

func samples(m measurement) ([]measuredSample, map[any]measuredSample, bool) {
	rows, _ := m.Metrics["replay_samples"].([]any)
	ordered := make([]measuredSample, 0, len(rows))
	byID := map[any]measuredSample{}
	for _, v := range rows {
		row := obj(v)
		key := row["source_log_id"]
		if n, ok := whole(key); ok {
			key = n
		} else if strings.TrimSpace(str(key)) == "" {
			return nil, nil, false
		}
		tok, ok := number(row["output_tokens"])
		if !ok || tok < 0 || math.Trunc(tok) != tok {
			return nil, nil, false
		}
		budget, _ := whole(row["fixed_output_budget"])
		check, hasCheck := row["coding_check"]
		s := measuredSample{id: key, tokens: tok, reason: row["finish_reason"], native: row["native_finish_reason"], budget: budget, check: obj(check), hasCheck: hasCheck}
		byID[key] = s
		ordered = append(ordered, s)
	}
	return ordered, byID, len(ordered) > 0 && len(ordered) == m.SampleSize && len(byID) == len(ordered)
}

type diagnostics struct {
	issues  []string
	changed int
	details []data
}

func (d *diagnostics) samples(m, b measurement, legacy, same, details bool) {
	baseline, _, bOK := samples(b)
	_, candidate, cOK := samples(m)
	if !bOK || !cOK || m.SampleSize != b.SampleSize {
		d.issues = append(d.issues, "Per-request comparison data is missing or the request sets differ")
		return
	}
	for _, before := range baseline {
		if _, ok := candidate[before.id]; !ok {
			d.issues = append(d.issues, "Per-request comparison data is missing or the request sets differ")
			return
		}
	}
	if !legacy {
		if issue := codingIssue(m, b, baseline, candidate); issue != "" {
			d.issues = append(d.issues, issue)
		}
	}
	var finishes, native, empty int
	for i, b := range baseline {
		c := candidate[b.id]
		reason := str(c.reason)
		fixed := reason == "length" && c.budget > 0 && c.budget == b.budget && float64(c.budget) == c.tokens && c.tokens == b.tokens
		terminal := reason == "stop" || reason == "tool_calls" || !legacy && reason == "function_call"
		if !reflect.DeepEqual(c.reason, b.reason) || !terminal && !fixed {
			finishes++
		}
		if !reflect.DeepEqual(c.native, b.native) {
			native++
		}
		if !legacy && reason == "stop" && b.tokens > 0 && c.tokens == 0 {
			empty++
		}
		if 5*c.tokens < 4*b.tokens || 5*c.tokens > 6*b.tokens {
			d.changed++
			if details && same {
				var pct any
				if b.tokens > 0 {
					pct = 100 * (c.tokens - b.tokens) / b.tokens
				}
				d.details = append(d.details, data{"request_number": i + 1, "baseline_tokens": b.tokens, "trial_tokens": c.tokens, "change_percent": pct})
			}
		}
	}
	if finishes > 0 {
		d.issues = append(d.issues, fmt.Sprintf("%d answers have a different or incomplete finish reason", finishes))
	}
	if native > 0 {
		d.issues = append(d.issues, fmt.Sprintf("%d answers have a different native finish reason", native))
	}
	if empty > 0 {
		s := "responses"
		if empty == 1 {
			s = "response"
		}
		d.issues = append(d.issues, fmt.Sprintf("%d text %s returned no output where the baseline returned tokens", empty, s))
	}
	if legacy && d.changed > 0 {
		d.issues = append(d.issues, fmt.Sprintf("%d answer lengths differ by more than 20%% from baseline", d.changed))
	}
	if !same {
		d.changed = 0
	}
}
func compare(m, b measurement, legacy, details bool) diagnostics {
	d := diagnostics{issues: []string{}, details: []data{}}
	if !m.complete() || !b.complete() {
		d.issues = append(d.issues, "A complete successful request measurement is missing")
	} else if legacy && (m.rate() == 0 || b.rate() == 0) {
		d.issues = append(d.issues, "A complete successful throughput measurement is missing")
	}
	n, bn := obj(m.Configuration["nightly"]), obj(b.Configuration["nightly"])
	if !legacy {
		if str(n["selection_policy"]) != selectionPolicy || str(bn["selection_policy"]) != selectionPolicy {
			d.issues = append(d.issues, "The measurements do not share the current selection policy")
		}
		if v, present := n["baseline_id"]; present {
			id, _ := whole(v)
			if id != b.ID {
				d.issues = append(d.issues, "The trial refers to a different baseline")
			}
		}
	}
	if s := str(n["series_key"]); s == "" || s != str(bn["series_key"]) {
		d.issues = append(d.issues, "Measurement environments differ")
	}
	id := str(sub(m.Configuration, "workload", "id"))
	same := id != "" && id == str(sub(b.Configuration, "workload", "id"))
	if !same {
		d.issues = append(d.issues, "Request datasets differ")
	}
	d.samples(m, b, legacy, same, details)
	if !legacy {
		d.issues = append(d.issues, latencyIssues(m, b)...)
	} else {
		before, after := b.latency("p95"), m.latency("p95")
		if before == 0 || after == 0 {
			d.issues = append(d.issues, "Comparable p95 request latency is missing")
		} else if after > 1.1*before {
			d.issues = append(d.issues, fmt.Sprintf("p95 latency increased by %.1f%% (maximum 10%%)", 100*(after/before-1)))
		}
	}
	return d
}
func comparison(m, b measurement, details bool) data {
	n := obj(m.Configuration["nightly"])
	p := n["selection_policy"]
	d := diagnostics{issues: []string{"No comparison baseline was recorded"}, details: []data{}}
	if b.ID != 0 {
		d = compare(m, b, p == nil, details)
	}
	if p != nil && str(p) != selectionPolicy {
		d.issues = []string{"Unknown selection policy"}
	} else if p == nil || b.ID == 0 {
		if recorded, ok := n["selection_issues"].([]any); ok {
			d.issues = []string{}
			for _, v := range recorded {
				if s, ok := v.(string); ok {
					d.issues = append(d.issues, s)
				}
			}
		} else if ok, _ := n["eligible_for_selection"].(bool); ok {
			d.issues = []string{}
		}
		if eligible, ok := n["eligible_for_selection"].(bool); ok && !eligible && len(d.issues) == 0 {
			d.issues = []string{"Excluded under the recorded selection policy"}
		}
		if b.ID == 0 {
			n, _ := whole(n["length_mismatches"])
			d.changed = int(n)
		}
	}
	out := data{"benchmark_id": m.ID, "baseline_id": n["baseline_id"], "selection_policy": p, "throughput": optional(m.rate()), "median_latency_ms": optional(m.latency("p50")), "p95_latency_ms": optional(m.latency("p95")), "baseline_median_latency_ms": optional(b.latency("p50")), "baseline_p95_latency_ms": optional(b.latency("p95")), "issues": d.issues, "length_mismatches": d.changed}
	if details {
		out["length_changes"] = d.details
	}
	return out
}
func summarize(runs []measurement, workload string, detailsID int64) data {
	byID := map[int64]measurement{}
	for _, r := range runs {
		byID[r.ID] = r
	}
	if workload == "" && len(runs) > 0 {
		workload = str(sub(runs[0].Configuration, "workload", "id"))
	}
	comparisons := []data{}
	var current, legacy []data
	hasCurrent := false
	for _, r := range runs {
		if workload == "" || workload != str(sub(r.Configuration, "workload", "id")) {
			continue
		}
		n := obj(r.Configuration["nightly"])
		id, _ := whole(n["baseline_id"])
		row := comparison(r, byID[id], r.ID == detailsID)
		comparisons = append(comparisons, row)
		if str(n["selection_policy"]) == selectionPolicy {
			hasCurrent = true
			if r.complete() && r.latency("p50") > 0 {
				current = append(current, row)
			}
		} else if n["selection_policy"] == nil && r.rate() > 0 {
			legacy = append(legacy, row)
		}
	}
	candidates := legacy
	if hasCurrent {
		candidates = current
		sort.SliceStable(candidates, func(i, j int) bool {
			a, b := candidates[i], candidates[j]
			x, y := a["median_latency_ms"].(float64), b["median_latency_ms"].(float64)
			if x == y {
				return a["benchmark_id"].(int64) < b["benchmark_id"].(int64)
			}
			return x < y
		})
	} else {
		sort.SliceStable(candidates, func(i, j int) bool {
			return candidates[i]["throughput"].(float64) > candidates[j]["throughput"].(float64)
		})
	}
	out := data{"best_observed": nil, "best_eligible": nil, "comparisons": comparisons}
	if len(candidates) > 0 {
		out["best_observed"] = candidates[0]
	}
	for _, r := range candidates {
		if len(r["issues"].([]string)) == 0 {
			out["best_eligible"] = r
			break
		}
	}
	return out
}
func (a *API) measurements(ctx context.Context, pairs []int64) (map[int64][]measurement, error) {
	grouped := make(map[int64][]measurement)
	if len(pairs) == 0 {
		return grouped, nil
	}
	rows, e := a.DB.QueryContext(ctx, `SELECT model_provider_id,id,configuration,metrics,sample_size,recorded_at FROM (
 SELECT model_provider_id,id,configuration,metrics,sample_size,recorded_at,row_number() OVER(PARTITION BY model_provider_id ORDER BY id DESC) AS recency
 FROM model_provider_benchmarks WHERE model_provider_id=ANY($1::int[])) ranked WHERE recency<=100 ORDER BY model_provider_id,id DESC`, pq.Array(pairs))
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var p int64
		var m measurement
		var c, r []byte
		var date *time.Time
		if e = rows.Scan(&p, &m.ID, &c, &r, &m.SampleSize, &date); e != nil {
			return nil, e
		}
		if e = decode(c, &m.Configuration); e != nil {
			return nil, e
		}
		if e = decode(r, &m.Metrics); e != nil {
			return nil, e
		}
		if date != nil {
			m.RecordedAt = date.Format(time.RFC3339Nano)
		}
		grouped[p] = append(grouped[p], m)
	}
	return grouped, rows.Err()
}
func configKeys(c data) data {
	out := data{}
	for k, v := range c {
		out[k] = v
	}
	if x, ok := out["kv_cache_memory"]; ok {
		if _, ok := out["kv_cache_memory_bytes"]; !ok {
			out["kv_cache_memory_bytes"] = x
		}
		delete(out, "kv_cache_memory")
	}
	return out
}
func view(row data, runs []measurement) data {
	if row == nil {
		return nil
	}
	out := data{}
	for _, key := range strings.Fields("benchmark_id throughput selection_policy median_latency_ms p95_latency_ms baseline_median_latency_ms baseline_p95_latency_ms") {
		out[key] = row[key]
	}
	idx := slices.IndexFunc(runs, func(m measurement) bool { return m.ID == row["benchmark_id"] })
	if idx < 0 {
		return out
	}
	m := runs[idx]
	out["settings"] = configKeys(obj(m.Configuration["serving"]))
	out["recorded_at"] = nil
	if m.RecordedAt != "" {
		out["recorded_at"] = m.RecordedAt
	}
	for key, name := range map[string]string{"ttft_s": "time_to_first_token_ms", "latency_s": "request_latency_ms"} {
		out[key] = nil
		v := sub(m.Metrics, name, "successful", "mean")
		if s, ok := v.(string); ok {
			v = json.Number(s)
		}
		if n := positive(v); n > 0 {
			out[key] = math.RoundToEven(n) / 1000
		}
	}
	return out
}

// BenchmarkInsights returns the bounded historical measurement view used by the node settings editor.
func (a *API) BenchmarkInsights(ctx context.Context, provider int64, current map[string]map[string]any) (map[string]map[string]any, error) {
	rows, err := a.DB.QueryContext(ctx, `SELECT m.name,mp.id FROM model_provider mp JOIN models m ON m.id=mp.model_id WHERE mp.provider_id=$1`, provider)
	if err != nil {
		return nil, err
	}
	names := map[int64]string{}
	var ids []int64
	for rows.Next() {
		var name string
		var id int64
		if e := rows.Scan(&name, &id); e != nil {
			rows.Close()
			return nil, e
		}
		ids = append(ids, id)
		names[id] = name
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	runs, err := a.measurements(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]any{}
	for id, name := range names {
		var result data
		summary := summarize(runs[id], "", 0)
		o, e := obj(summary["best_observed"]), obj(summary["best_eligible"])
		if o != nil || e != nil {
			eligible := view(e, runs[id])
			if eligible != nil {
				eligible["baseline_throughput"] = nil
				b, _ := whole(e["baseline_id"])
				for _, c := range summary["comparisons"].([]data) {
					if c["benchmark_id"] == b {
						eligible["baseline_throughput"] = c["throughput"]
						break
					}
				}
			}
			result = data{"best_eligible": eligible, "best_observed": view(o, runs[id]), "eligible_for_comparison": eligible != nil, "current": configKeys(current[name])}
		}
		out[name] = result
	}
	return out, nil
}
