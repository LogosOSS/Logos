package nightly

import (
	"context"
	"database/sql"
	"maps"
	"slices"

	"github.com/lib/pq"
)

// Compute the optimizer and notification from durable measurements in the same
// transaction that clears the restoration journal. This also handles old journals.
func roundSummary(ctx context.Context, tx *sql.Tx, pair int64, search data, report []data) (data, data, error) {
	state := maps.Clone(obj(search["state"]))
	if state == nil {
		state = data{}
	}
	measured, successful := map[int64]bool{}, map[int64]bool{}
	var baseline, adopted int64
	for _, entry := range report {
		id := int64(numeric(entry["benchmark_id"]))
		if id != 0 {
			measured[id] = true
		}
		if entry["status"] == "success" {
			successful[id] = true
		}
		if entry["status"] == "adopted" {
			adopted = id
		}
		if baseline == 0 {
			if entry["status"] == "success" && numeric(entry["configuration"]) == 1 {
				baseline = id
			} else if entry["kind"] == "trial" || entry["kind"] == "confirmation" {
				baseline = int64(numeric(entry["baseline_id"]))
			}
		}
	}
	ids := slices.Sorted(maps.Keys(measured))
	if baseline > 0 && !measured[baseline] {
		ids = append(ids, baseline)
	}
	rows, e := tx.QueryContext(ctx, "SELECT id,configuration,metrics,sample_size FROM model_provider_benchmarks WHERE model_provider_id=$1 AND id=ANY($2::int[]) ORDER BY id", pair, pq.Array(ids))
	if e != nil {
		return nil, nil, e
	}
	runs := map[int64]measurement{}
	for rows.Next() {
		var m measurement
		var c, metrics []byte
		if e = rows.Scan(&m.ID, &c, &metrics, &m.SampleSize); e == nil {
			e = decode(c, &m.Configuration)
		}
		if e == nil {
			e = decode(metrics, &m.Metrics)
		}
		if e != nil {
			rows.Close()
			return nil, nil, e
		}
		runs[m.ID] = m
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return nil, nil, e
	}
	base := runs[baseline]
	eligibleBase := isEligible(base, base, true)
	winner := base
	var selected measurement
	for _, id := range slices.Sorted(maps.Keys(runs)) {
		m := runs[id]
		if id != baseline && eligibleBase && isEligible(m, base, true) && m.latency("p50") < winner.latency("p50") {
			winner = m
		}
		if !measured[id] {
			continue
		}
		ref := runs[int64(numeric(sub(m.Configuration, "nightly", "baseline_id")))]
		d := comparison(m, ref, false)
		fields := data{"eligible_for_selection": len(d["issues"].([]string)) == 0, "selection_issues": d["issues"], "length_mismatches": d["length_mismatches"]}
		raw, e := asJSON(fields)
		if e != nil {
			return nil, nil, e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE model_provider_benchmarks SET configuration=jsonb_set(configuration,'{nightly}',coalesce(configuration->'nightly','{}'::jsonb)||$2::jsonb) WHERE id=$1 AND model_provider_id=$3", id, raw, pair); e != nil {
			return nil, nil, e
		}
		if successful[id] && m.complete() && eligibleBase && sub(m.Configuration, "nightly", "selection_policy") == selectionPolicy && ref.ID == baseline && isEligible(m, base, true) {
			if selected.ID != adopted || adopted == 0 {
				if selected.ID == 0 || id == adopted || m.latency("p50") < selected.latency("p50") {
					selected = m
				}
			}
		}
	}
	if eligibleBase {
		state["reference_id"] = search["reference_id"]
		if state["reference_id"] == nil {
			state["reference_id"] = baseline
		}
		if previous := positive(state["best_median_latency_ms"]); previous == 0 || winner.latency("p50") < previous {
			state["best_benchmark_id"], state["best_parameters"], state["best_median_latency_ms"], state["best_throughput"] = winner.ID, sub(winner.Configuration, "nightly", "parameters"), winner.latency("p50"), optional(winner.rate())
		}
		if original, ok := search["adaptive_baseline"]; ok {
			state["adaptive_baseline"] = original
			attempted := []data{}
			add := func(p data) {
				if !slices.ContainsFunc(attempted, func(old data) bool { return equal(old, p) }) {
					attempted = append(attempted, p)
				}
			}
			switch raw := search["attempted"].(type) {
			case []data:
				for _, p := range raw {
					add(p)
				}
			case []any:
				for _, v := range raw {
					add(obj(v))
				}
			}
			for _, r := range report {
				if r["kind"] == "trial" && slices.Contains([]string{"success", "failed", "stalled"}, str(r["status"])) {
					add(obj(r["parameters"]))
				}
			}
			state["attempted_parameters"] = attempted[max(0, len(attempted)-128):]
			if pending := pendingRefinements(search, attempted); len(pending) > 0 {
				state["refinements"] = pending
			} else {
				delete(state, "refinements")
			}
		}
		state["iterations"] = int(numeric(state["iterations"])) + 1
		state["guardrails"] = data{"output_token_warning_ratio": []float64{0.8, 1.2}, "max_p95_latency_ratio": 1.0}
	}
	return state, measureResult(selected, base), nil
}
