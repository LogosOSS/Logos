package nightly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func nodeLimit() (int, error) {
	n, e := strconv.Atoi(setting("LOGOS_MAINTENANCE_MAX_NODES", "1"))
	if e != nil || n < 1 {
		return 0, errors.New("LOGOS_MAINTENANCE_MAX_NODES must be a positive integer")
	}
	return n, nil
}

func (a *API) policy(ctx context.Context, now *time.Time) (data, error) {
	user := sourceUsername()
	if user == "" {
		return data{"kind": "selected", "username": nil, "request_count": nil}, nil
	}
	result := data{"kind": "recent_user", "username": user, "request_count": sourceRequestCount}
	if now == nil {
		return result, nil
	}
	w, e := a.readWindow(ctx)
	if e != nil {
		return nil, e
	}
	loc, e := time.LoadLocation(w.Timezone)
	if e != nil {
		return nil, e
	}
	local := now.In(loc)
	start, e := time.ParseInLocation("2006-01-02 15:04", local.Format(time.DateOnly)+" "+w.Start, loc)
	if e != nil {
		return nil, e
	}
	var owner sql.NullInt64
	var cutoff time.Time
	var problem sql.NullString
	var ready bool
	var count int
	e = a.DB.QueryRowContext(ctx, `SELECT user_id,cutoff,error,requests IS NOT NULL, coalesce(jsonb_array_length(requests),$3) FROM automatic_benchmark_request_sources WHERE day=$1::date AND username=$2`, start.Format(time.DateOnly), user, sourceRequestCount).Scan(&owner, &cutoff, &problem, &ready, &count)
	if errors.Is(e, sql.ErrNoRows) {
		result["ready"] = false
		result["cutoff"] = nil
		result["error"] = nil
		return result, nil
	}
	if e != nil {
		return nil, e
	}
	result["user_id"] = nil
	if owner.Valid {
		result["user_id"] = owner.Int64
	}
	result["cutoff"] = cutoff
	result["ready"] = ready
	result["request_count"] = count
	result["error"] = nil
	if problem.Valid {
		result["error"] = problem.String
	}
	return result, nil
}
func (a *API) statusRow(ctx context.Context, id int64) (data, error) {
	var raw []byte
	err := a.DB.QueryRowContext(ctx, `SELECT row_to_json(q) FROM (SELECT model_provider_id,enabled,last_run_date,status,report,workload_id,optimizer,window_revision,last_run_window_revision,recovery IS NOT NULL AS recovery_required FROM nightly_benchmarks WHERE model_provider_id=$1) q`, id).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return data{"model_provider_id": id, "enabled": false, "status": "disabled", "report": []any{}, "recovery_required": false, "workload_id": nil, "optimizer": data{}}, nil
	}
	if err != nil {
		return nil, err
	}
	var out data
	err = decode(raw, &out)
	return out, err
}
func (a *API) loadSnapshot(ctx context.Context, id string, model int64) (snapshot, []data, error) {
	var s snapshot
	var raw []byte
	var created time.Time
	err := a.DB.QueryRowContext(ctx, `SELECT id,name,model_id,model_name,provenance,request_count,requests,created_at FROM benchmark_workloads WHERE id=$1 AND model_id=$2`, id, model).Scan(&s.ID, &s.Name, &s.Model, &s.ModelName, &s.Provenance, &s.Count, &raw, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil, bad("Request snapshot is unavailable for this model")
	}
	if err != nil {
		return s, nil, err
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	var requests []data
	if err := d.Decode(&requests); err != nil {
		return s, nil, err
	}
	checked, _, err := content(s.Model, s.Provenance, requests)
	if err != nil || checked != s.ID {
		return s, nil, bad("Request snapshot checksum does not match")
	}
	if len(requests) != s.Count {
		return s, nil, bad("Request snapshot count does not match")
	}
	s.coding = codingChecks(s.Provenance, requests)
	s.Created = isoTime(created)
	return s, requests, nil
}

type update struct {
	Pair        int64           `json:"model_provider_id"`
	Enabled     *bool           `json:"enabled"`
	Expected    *bool           `json:"expected_enabled"`
	Workload    json.RawMessage `json:"workload_id"`
	OldWorkload *string         `json:"expected_workload_id"`
}

func checksum(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (a *API) setEnabled(ctx context.Context, u update, workload *string) (data, error) {
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, "INSERT INTO nightly_benchmarks(model_provider_id) VALUES($1) ON CONFLICT DO NOTHING", u.Pair); e != nil {
		return nil, e
	}
	mutates := u.Workload != nil
	result, e := tx.ExecContext(ctx, `UPDATE nightly_benchmarks SET enabled=$2,updated_at=now(),workload_id=CASE WHEN $4 THEN $5::text ELSE workload_id END,
 optimizer=CASE WHEN $4 AND workload_id IS DISTINCT FROM $5::text THEN jsonb_strip_nulls(jsonb_build_object('nightly_session',optimizer->'nightly_session')) ELSE optimizer END,
 status=CASE WHEN recovery IS NOT NULL THEN status WHEN status IN('continuing','waiting_for_capacity') THEN status WHEN $2 THEN 'scheduled' ELSE 'disabled' END
 WHERE model_provider_id=$1 AND enabled=$3 AND (NOT $2 OR recovery IS NULL) AND (NOT $4 OR (workload_id IS NOT DISTINCT FROM $6::text AND recovery IS NULL AND status NOT IN('running','preparing','continuing','recovery_required')))`, u.Pair, *u.Enabled, *u.Expected, mutates, workload, u.OldWorkload)
	if e != nil {
		return nil, e
	}
	n, e := result.RowsAffected()
	if e != nil {
		return nil, e
	}
	if n != 1 {
		return nil, bad("Nightly state changed or recovery is required. Refresh before confirming.")
	}
	if e = tx.Commit(); e != nil {
		return nil, e
	}
	return a.statusRow(ctx, u.Pair)
}
func (a *API) configure(w http.ResponseWriter, r *http.Request) {
	var u update
	if !receive(w, r, &u) {
		return
	}
	if u.Pair < 1 || u.Enabled == nil || u.Expected == nil || u.OldWorkload != nil && !checksum(*u.OldWorkload) {
		fail(w, 422, "Invalid nightly configuration")
		return
	}
	var workload *string
	if u.Workload != nil && (json.Unmarshal(u.Workload, &workload) != nil || workload != nil && !checksum(*workload)) {
		fail(w, 422, "Invalid workload checksum")
		return
	}
	t, e := a.target(r.Context(), u.Pair)
	if errors.Is(e, sql.ErrNoRows) || e == nil && t.Kind != "logosnode" {
		fail(w, 400, "Nightly benchmarks require a Logos worker")
		return
	}
	if e != nil {
		fail(w, 503, "Benchmark storage unavailable")
		return
	}
	if *u.Enabled {
		ready := false
		if a.Registry != nil {
			snap, e := a.Registry.Snapshot(t.Provider)
			ready = e == nil && string(snap.Runtime["supports_nightly_gpu_budget"]) == "true"
		}
		if !ready {
			fail(w, 409, "Update and connect this worker before enabling nightly runs")
			return
		}
	}
	if u.Workload != nil {
		if sourceUsername() != "" {
			fail(w, 409, "This deployment samples the configured user's FULL requests before the first nightly benchmark")
			return
		}
		if workload != nil {
			if _, _, e = a.loadSnapshot(r.Context(), *workload, t.Model); e != nil {
				var user invalidInput
				if errors.As(e, &user) {
					fail(w, 409, e.Error())
				} else {
					fail(w, 503, "Benchmark storage unavailable")
				}
				return
			}
		}
	}
	row, e := a.setEnabled(r.Context(), u, workload)
	if e != nil {
		var stale invalidInput
		if errors.As(e, &stale) {
			fail(w, 409, e.Error())
		} else {
			fail(w, 503, "Benchmark storage unavailable")
		}
		return
	}
	current, e := a.readWindow(r.Context())
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	row["window"] = current
	row["workload_policy"], _ = a.policy(r.Context(), nil)
	row["max_maintenance_nodes"], _ = nodeLimit()
	reply(w, 200, row)
}
