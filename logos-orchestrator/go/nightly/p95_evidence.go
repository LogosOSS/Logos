package nightly

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"math"
)

// The scheduler reads result only after the benchmark closes its done channel.
type p95Capture struct {
	role     string
	evidence data
	result   measurement
}

func (c *p95Capture) recordJob(ctx context.Context, tx *sql.Tx, pair, id int64) error {
	pending := maps.Clone(c.evidence)
	pending["repeat_"+c.role] = data{"job_id": id}
	return saveRecheck(ctx, tx, pair, pending)
}

type recheckStore interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func saveRecheck(ctx context.Context, db recheckStore, pair int64, evidence data) error {
	raw, err := asJSON(evidence)
	if err != nil {
		return err
	}
	status, err := db.ExecContext(ctx, `UPDATE model_provider_benchmarks
        SET configuration=jsonb_set(configuration,'{nightly,p95_recheck}',$3::jsonb)
        WHERE model_provider_id=$1 AND id=$2 AND jsonb_typeof(configuration->'nightly')='object'
          AND coalesce(configuration#>>'{nightly,p95_recheck,status}','started')='started'`,
		pair, evidence["candidate_id"], raw)
	if err != nil {
		return err
	}
	n, err := status.RowsAffected()
	if err == nil && n != 1 {
		return errors.New("diagnostic trial is unavailable or already finalized")
	}
	return err
}

// Keep the last durable arm if the scheduler went away during the replay.
func interruptRecheck(ctx context.Context, tx *sql.Tx, pair, candidate int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE model_provider_benchmarks
        SET configuration=jsonb_set(configuration,'{nightly,p95_recheck}',
             (configuration#>'{nightly,p95_recheck}') || '{"status":"partial","reason":"Diagnostic measurement interrupted"}'::jsonb)
        WHERE model_provider_id=$1 AND id=$2 AND configuration#>>'{nightly,p95_recheck,status}'='started'`,
		pair, candidate)
	return err
}

func timings(m measurement) data {
	return data{"median_latency_ms": optional(m.latency("p50")), "p95_latency_ms": optional(m.latency("p95"))}
}

func (p p95Recheck) evidence() data {
	return data{
		"status": "started", "repeat_passed": nil, "workload_id": p.search["workload_id"],
		"baseline_id": p.original.ID, "candidate_id": p.candidate.ID,
		"original_baseline": timings(p.original), "original_candidate": timings(p.candidate),
	}
}

func matchesRepeat(m, prior measurement, workload string) bool {
	cfg, original := m.Configuration, prior.Configuration
	return m.ID > 0 && workload != "" && sub(cfg, "workload", "id") == workload &&
		sameJSON(sub(cfg, "workload", "coding_checks"), sub(original, "workload", "coding_checks")) &&
		m.SampleSize == prior.SampleSize && len(obj(cfg["serving"])) > 0 && sameJSON(cfg["serving"], original["serving"])
}

// Compare repeats against one another. Neither replay becomes a production candidate.
func (p p95Recheck) observe(evidence data, role string, m, base measurement) bool {
	original := p.candidate
	if role == "baseline" {
		original, base = p.original, m
	}
	if !matchesRepeat(m, original, str(p.search["workload_id"])) {
		evidence["reason"] = "No complete repeat with the original workload and serving settings"
		return false
	}
	m.Configuration["nightly"] = data{"baseline_id": base.ID, "series_key": p.search["series_key"], "selection_policy": selectionPolicy}
	observed := timings(m)
	observed["job_id"] = m.ID
	evidence["repeat_"+role] = observed
	if observed["median_latency_ms"] == nil || observed["p95_latency_ms"] == nil {
		evidence["reason"] = "Repeat latency unavailable"
		return false
	}
	issues := compare(m, base, false, false).issues
	if role == "candidate" {
		evidence["status"], evidence["repeat_issues"], evidence["repeat_passed"] = "completed", issues, len(issues) == 0
		return true
	}
	if len(issues) > 0 {
		evidence["reason"], evidence["repeat_issues"] = "Repeated baseline did not pass its checks", issues
		return false
	}
	for _, key := range []string{"median", "p95"} {
		field := key + "_latency_ms"
		first := positive(sub(evidence, "original_baseline", field))
		spread := math.Abs(positive(observed[field]) - first)
		evidence["baseline_"+key+"_spread_ms"] = spread
		evidence["baseline_"+key+"_spread_percent"] = spread / first * 100
	}
	return true
}
