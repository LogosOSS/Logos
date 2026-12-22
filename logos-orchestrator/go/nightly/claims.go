package nightly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/lib/pq"
	"logos.local/orchestrator/worker"
	"maps"
	"slices"
	"strconv"
	"time"
)

func asJSON(v any) (string, error) { b, e := json.Marshal(v); return string(b), e }
func (a *API) claim(ctx context.Context, w window, day string, pair, provider int64, plan []int64) (bool, error) {
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return false, e
	}
	defer tx.Rollback()
	d, e := defaults()
	if e != nil {
		return false, e
	}
	var valid bool
	if e = tx.QueryRowContext(ctx, `SELECT coalesce(window_start,$1::time)=$3::time AND coalesce(window_end,$2::time)=$4::time FROM maintenance_window WHERE singleton FOR SHARE`, d.Start, d.End, w.Start, w.End).Scan(&valid); e != nil || !valid {
		return false, e
	}
	var last, status string
	var revision, old int64
	var raw []byte
	e = tx.QueryRowContext(ctx, `SELECT coalesce(last_run_date::text,''),last_run_window_revision,window_revision,optimizer,status FROM nightly_benchmarks WHERE model_provider_id=$1 AND enabled AND recovery IS NULL FOR UPDATE`, pair).Scan(&last, &old, &revision, &raw, &status)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	var optimizer data
	if e = decode(raw, &optimizer); e != nil {
		return false, e
	}
	if optimizer == nil {
		optimizer = data{}
	}
	session := obj(optimizer["nightly_session"])
	same := last == day && old == revision
	resumable := status == "continuing" || status == capacityWaiting || len(plan) > 0 && status == "running"
	if same && !resumable || last > day {
		return false, nil
	}
	slot := last == day && session["slot_released"] != true
	if !slot {
		var n int
		e = tx.QueryRowContext(ctx, `SELECT count(*) FROM nightly_benchmarks WHERE last_run_date=$1::date AND coalesce(optimizer->'nightly_session'->>'slot_released','false')!='true'`, day).Scan(&n)
		if e != nil || n >= slots() {
			return false, e
		}
	}
	if str(session["date"]) != day || int64(numeric(session["window_revision"])) != revision {
		delete(optimizer, "last_round_result")
		session = data{"date": day, "window_revision": revision, "rounds": 0, "trials_used": 0, "successful_configurations": 0, "slot_from_previous_window": slot && !same}
	}
	if len(plan) > 0 && session["trial_budget"] == nil {
		i := slices.Index(plan, pair)
		if i < 0 {
			return false, errors.New("worker plan does not contain its selected model")
		}
		budget := 12 / len(plan)
		if i < 12%len(plan) {
			budget++
		}
		session["worker_id"], session["worker_plan"], session["trial_budget"] = provider, plan, budget
	}
	session["slot_released"] = false
	optimizer["nightly_session"] = session
	encoded, e := asJSON(optimizer)
	if e != nil {
		return false, e
	}
	_, e = tx.ExecContext(ctx, `UPDATE nightly_benchmarks SET last_run_date=$2::date,last_run_window_revision=window_revision,status='running',report='[]',optimizer=$3::jsonb WHERE model_provider_id=$1`, pair, day, encoded)
	if e != nil {
		return false, e
	}
	return true, tx.Commit()
}
func (a *API) saveJournal(ctx context.Context, pair int64, state string, report []data, recovery data) error {
	var journal any
	if recovery != nil {
		j, e := asJSON(recovery)
		if e != nil {
			return e
		}
		journal = j
	}
	if report == nil {
		report = []data{}
	}
	r, e := asJSON(report)
	if e != nil {
		return e
	}
	result, e := a.DB.ExecContext(ctx, `UPDATE nightly_benchmarks SET status=$2,report=$3::jsonb,recovery=$4::jsonb,updated_at=now() WHERE model_provider_id=$1`, pair, state, r, journal)
	if e != nil {
		return e
	}
	n, e := result.RowsAffected()
	if e != nil {
		return e
	}
	if n != 1 {
		return errors.New("nightly schedule disappeared")
	}
	if a.Registry != nil {
		a.Registry.SetBenchmarkJournal(pair, journalHold(recovery))
	}
	return nil
}
func (a *API) activeBenchmarks(ctx context.Context, except []int64) (bool, error) {
	var active bool
	e := a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND NOT(id=ANY($1::int[]))) OR EXISTS(SELECT FROM maintenance_benchmark)`, pq.Array(append([]int64{}, except...))).Scan(&active)
	return active, e
}
func (a *API) pendingJobs(ctx context.Context, pair int64) ([]int64, error) {
	rows, e := a.DB.QueryContext(ctx, `SELECT id FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'nightly'='true' AND request_payload->>'model_provider_id'=$1`, strconv.FormatInt(pair, 10))
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}
func (a *API) checked(ctx context.Context, pair int64, now time.Time) (data, error) {
	row, e := a.statusRow(ctx, pair)
	if e != nil {
		return nil, e
	}
	if row["enabled"] != true {
		return nil, stopped("disabled")
	}
	w, e := a.readWindow(ctx)
	if e != nil {
		return nil, e
	}
	start, end, e := w.bounds(now)
	if e != nil {
		return nil, e
	}
	if now.Before(start) || !now.Before(end) || str(row["last_run_date"]) != "" && str(row["last_run_date"]) != start.Format(time.DateOnly) || numeric(row["window_revision"]) != numeric(row["last_run_window_revision"]) {
		return nil, stopped("window_closed")
	}
	return row, nil
}

type stopped string

func (s stopped) Error() string { return string(s) }
func (a *API) recordComparison(ctx context.Context, id, baseline int64, parameters, original, search data, source string, confirms int64) error {
	before := data{}
	for k := range parameters {
		before[k] = original[k]
	}
	record := data{"selection_policy": selectionPolicy, "baseline_id": baseline, "parameters": parameters, "original": before}
	if source != "" {
		record["selection_source"] = source
	}
	if confirms > 0 {
		record["confirms_benchmark_id"] = confirms
	}
	if search != nil {
		for _, k := range []string{"series_key", "reference_id", "workload_id", "source_selection"} {
			record[k] = search[k]
		}
	}
	if id == baseline && search["baseline_key"] != nil {
		record["baseline_key"] = search["baseline_key"]
		record["measurement_seconds"] = search["measurement_seconds"]
	}
	payload, e := asJSON(data{"nightly": record})
	if e != nil {
		return e
	}
	_, e = a.DB.ExecContext(ctx, "UPDATE model_provider_benchmarks SET configuration=configuration||$2::jsonb WHERE id=$1", id, payload)
	return e
}
func (a *API) finishRound(ctx context.Context, pair int64, state string, report []data, search, recovery data, resume bool) error {
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var day, previous, provider string
	var revision, model int64
	var enabled bool
	var optimizer, journal []byte
	e = tx.QueryRowContext(ctx, `SELECT coalesce(n.last_run_date::text,''),n.last_run_window_revision,n.status,n.optimizer,n.enabled,n.recovery,mp.model_id,p.name FROM nightly_benchmarks n JOIN model_provider mp ON mp.id=n.model_provider_id JOIN providers p ON p.id=mp.provider_id WHERE n.model_provider_id=$1 FOR UPDATE OF n`, pair).Scan(&day, &revision, &previous, &optimizer, &enabled, &journal, &model, &provider)
	if e != nil {
		return e
	}
	var old, orig data
	if e = decode(optimizer, &old); e != nil {
		return e
	}
	if journal != nil {
		if e = decode(journal, &orig); e != nil {
			return e
		}
	}
	updated := maps.Clone(old)
	if updated == nil {
		updated = data{}
	}
	session := obj(updated["nightly_session"])
	same := session != nil && str(session["date"]) == day && int64(numeric(session["window_revision"])) == revision
	if !same {
		session = data{"date": day, "window_revision": revision, "rounds": 0, "successful_configurations": 0}
		delete(updated, "last_round_result")
	}
	if search != nil {
		var result data
		updated, result, e = roundSummary(ctx, tx, pair, search, report)
		if e != nil {
			return e
		}
		if updated == nil {
			updated = data{}
		}
		if result != nil {
			updated["last_round_result"] = result
		} else if same {
			updated["last_round_result"] = old["last_round_result"]
		}
		if id, ok := search["baseline_id"]; ok {
			session["baseline_id"] = id
		}
	}
	successful := 0
	trialIDs := map[int64]bool{}
	for _, v := range arr(orig["trial_jobs"]) {
		trialIDs[int64(numeric(v))] = true
	}
	dispatched := orig["last_job_id"] != nil || len(trialIDs) > 0
	for _, r := range report {
		if r["status"] == "success" {
			successful++
		}
		if r["benchmark_id"] != nil || r["job_id"] != nil {
			dispatched = true
		}
		if r["kind"] == "trial" && numeric(r["job_id"]) > 0 {
			trialIDs[int64(numeric(r["job_id"]))] = true
		}
		if r["status"] == "adopted" {
			if !enabled {
				return errors.New("Nightly schedule disabled before adoption committed")
			}
			updated["production_adoption"], session["production_adoption"] = r, r
		}
	}
	if day != "" && slices.Contains([]string{"running", "preparing", "recovery_required"}, previous) {
		if candidate, ok := whole(orig["p95_recheck_for"]); ok && candidate > 0 {
			session["p95_recheck_for"] = candidate
			if e = interruptRecheck(ctx, tx, pair, candidate); e != nil {
				return e
			}
		}
		session["trials_used"] = int(numeric(session["trials_used"])) + len(trialIDs)
		if state == capacityWaiting && numeric(session["rounds"]) == 0 && session["slot_from_previous_window"] != true && !dispatched {
			session["slot_released"] = true
		}
		if dispatched || session["worker_plan"] == nil && (state != capacityWaiting || successful > 0) {
			session["rounds"] = int(numeric(session["rounds"])) + 1
			session["successful_configurations"] = int(numeric(session["successful_configurations"])) + successful
		}
		if search == nil && len(trialIDs) > 0 && str(orig["trial_start_key"]) != "" {
			if e = rememberTrials(ctx, tx, session, str(orig["trial_start_key"]), trialIDs); e != nil {
				return e
			}
		}
		updated["nightly_session"] = session
	}
	if state == "failed" || len(state) >= 11 && state[:11] == "interrupted" {
		var reason string
		for i := len(report) - 1; i >= 0; i-- {
			if reason = str(report[i]["reason"]); reason != "" {
				break
			}
		}
		if reason != "" {
			session["interruption_reason"] = reason
		} else if state != "failed" {
			session["interruption_reason"] = "The previous execution ended before worker restoration was confirmed."
		}
	}
	if state == "interrupted_recovered" && resume && enabled {
		n := int(numeric(session["recovery_resumes"]))
		if n < 2 {
			session["recovery_resumes"] = n + 1
			state = "continuing"
		} else {
			session["recovery_retry_limit_reached"] = true
		}
	}
	if recovery != nil {
		report = []data{}
	}
	if report == nil {
		report = []data{}
	}
	j, e := asJSON(updated)
	if e != nil {
		return e
	}
	out, e := asJSON(report)
	if e != nil {
		return e
	}
	var retained any
	if recovery != nil {
		retained, e = asJSON(recovery)
		if e != nil {
			return e
		}
	}
	_, e = tx.ExecContext(ctx, `UPDATE nightly_benchmarks SET status=$2,report=$3::jsonb,recovery=$4::jsonb,optimizer=$5::jsonb,updated_at=now() WHERE model_provider_id=$1`, pair, state, out, retained, j)
	if e != nil {
		return e
	}
	if day != "" && recovery == nil && state != "continuing" && state != capacityWaiting {
		payload := data{"model_provider_id": pair, "model_id": model, "provider_name": provider, "date": day, "status": state, "reference_id": updated["reference_id"], "best_benchmark_id": updated["best_benchmark_id"], "production_adoption": session["production_adoption"], "interruption_reason": session["interruption_reason"], "recovery_resumes": int(numeric(session["recovery_resumes"])), "recovery_retry_limit_reached": session["recovery_retry_limit_reached"] == true, "benchmark_id": nil, "successful_configurations": successful, "rounds": 1}
		for _, k := range []string{"successful_configurations", "rounds"} {
			if x, ok := session[k]; ok {
				payload[k] = x
			}
		}
		maps.Copy(payload, obj(updated["last_round_result"]))
		key := fmt.Sprintf("nightly:%d:%s", pair, day)
		if revision > 0 {
			key += ":" + strconv.FormatInt(revision, 10)
		}
		if e = enqueue(ctx, tx, key, payload); e != nil {
			return e
		}
	}
	return tx.Commit()
}
func enqueue(ctx context.Context, tx *sql.Tx, key string, payload data) error {
	p, e := asJSON(payload)
	if e != nil {
		return e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO benchmark_completion_events(event_id,payload) VALUES($1,$2::jsonb) ON CONFLICT(event_id) DO NOTHING`, key, p)
	return e
}
func rememberTrials(ctx context.Context, tx *sql.Tx, session data, key string, ids map[int64]bool) error {
	parameters := []any{}
	record := obj(session["default_dataset_trials"])
	if str(record["start_key"]) == key {
		parameters = arr(record["parameters"])
	}
	ordered := make([]int64, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	slices.Sort(ordered)
	rows, e := tx.QueryContext(ctx, "SELECT request_payload->'serving_overrides' FROM jobs WHERE id=ANY($1::int[]) ORDER BY id", pq.Array(ordered))
	if e != nil {
		return e
	}
	defer rows.Close()
	seen := map[string]bool{}
	for _, p := range parameters {
		s, e := digest(p)
		if e != nil {
			return e
		}
		seen[s] = true
	}
	for rows.Next() {
		var raw []byte
		if e = rows.Scan(&raw); e != nil {
			return e
		}
		v := data{}
		if raw == nil {
			continue
		}
		if e = decode(raw, &v); e != nil {
			return e
		}
		filtered := data{}
		for _, k := range variedKeys {
			if v[k] != nil {
				filtered[k] = v[k]
			}
		}
		if len(filtered) == 0 {
			continue
		}
		s, e := digest(filtered)
		if e != nil {
			return e
		}
		if !seen[s] {
			parameters = append(parameters, filtered)
			seen[s] = true
		}
	}
	session["default_dataset_trials"] = data{"start_key": key, "parameters": parameters}
	return rows.Err()
}

func journalHold(j data) worker.JournalHold {
	if j == nil {
		return worker.JournalHold{}
	}
	model := "*"
	if j["model_scoped"] == true && str(j["model"]) != "" {
		model = str(j["model"])
	}
	return worker.JournalHold{Provider: int64(numeric(j["provider_id"])), Model: model, Lane: str(j["lane_id"])}
}

// RestoreJournals fences unfinished model or worker mutations before HTTP admission starts.
func (a *API) RestoreJournals(ctx context.Context) error {
	if a.Registry == nil {
		return nil
	}
	rows, e := a.DB.QueryContext(ctx, "SELECT model_provider_id,recovery FROM nightly_benchmarks WHERE recovery IS NOT NULL")
	if e != nil {
		return e
	}
	defer rows.Close()
	holds := map[int64]worker.JournalHold{}
	for rows.Next() {
		var pair int64
		var raw []byte
		if e = rows.Scan(&pair, &raw); e != nil {
			return e
		}
		var j data
		if e = decode(raw, &j); e != nil {
			return e
		}
		h := journalHold(j)
		if h.Provider <= 0 {
			return errors.New("nightly recovery journal has no provider")
		}
		holds[pair] = h
	}
	if e = rows.Err(); e != nil {
		return e
	}
	a.Registry.RestoreBenchmarkJournals(holds)
	return nil
}
