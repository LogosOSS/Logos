package nightly

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/worker"
)

func baselineSettings(current data, workload *snapshot) runSettings {
	settings := initialRun()
	settings.Samples = 50
	settings.MaxOutput = 512
	settings.Profile = "concurrent"
	settings.Concurrency = 4
	settings.Overrides = data{}
	for _, k := range []string{"max_num_seqs", "max_num_batched_tokens"} {
		if n := current[k]; numeric(n) > 0 {
			settings.Overrides[k] = n
		}
	}
	if workload != nil {
		settings.Workload = &workload.ID
		settings.Samples = workload.Count
	}
	return settings
}
func publicPlan(s runSettings) data {
	overrides := data{}
	for _, key := range strings.Fields("tensor_parallel_size pipeline_parallel_size attention_backend kv_cache_dtype kv_cache_memory_bytes max_num_seqs max_num_batched_tokens enable_prefix_caching max_model_len gpu_memory_utilization quantization dtype enforce_eager disable_custom_all_reduce hf_overrides speculative_config") {
		overrides[key] = s.Overrides[key]
	}
	return data{"dataset": s.Dataset, "subset": s.Subset, "split": s.Split, "text_column": s.TextColumn, "profile": s.Profile, "concurrency": s.Concurrency, "seed": s.Seed, "serving_overrides": overrides, "workload_id": s.Workload, "samples": s.Samples, "max_output_tokens": s.MaxOutput}
}
func (a *API) listWorkloads(ctx context.Context, id int64) ([]snapshot, error) {
	rows, err := a.DB.QueryContext(ctx, `SELECT id,name,model_id,model_name,provenance,request_count,created_at FROM benchmark_workloads WHERE model_id=$1 ORDER BY created_at DESC LIMIT 50`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []snapshot{}
	for rows.Next() {
		var s snapshot
		var t time.Time
		if err := rows.Scan(&s.ID, &s.Name, &s.Model, &s.ModelName, &s.Provenance, &s.Count, &t); err != nil {
			return nil, err
		}
		s.Created = isoTime(t)
		out = append(out, s)
	}
	return out, rows.Err()
}
func baselineID(report []any) int64 {
	for _, v := range report {
		r := obj(v)
		if numeric(r["configuration"]) == 1 && str(r["status"]) == "success" {
			return int64(numeric(r["benchmark_id"]))
		}
	}
	for i := len(report) - 1; i >= 0; i-- {
		r := obj(report[i])
		if slices.Contains([]string{"trial", "confirmation"}, str(r["kind"])) && numeric(r["baseline_id"]) > 0 {
			return int64(numeric(r["baseline_id"]))
		}
	}
	return 0
}
func trialValue(k string, v any) any {
	switch k {
	case "max_num_seqs", "max_num_batched_tokens":
		if k == "max_num_seqs" && (v == nil || numeric(v) == 0) {
			return "Auto"
		}
		if n, ok := whole(v); ok && n > 0 {
			return n
		}
		if n, ok := v.(int64); ok && n > 0 {
			return n
		}
		return nil
	case "kv_cache_dtype":
		switch str(v) {
		case "", "auto":
			return "Auto"
		case "fp8", "fp8_e4m3":
			return "fp8"
		default:
			return "Custom"
		}
	case "enable_prefix_caching":
		if b, ok := v.(bool); ok {
			return b
		}
		return nil
	default:
		switch str(v) {
		case "":
			return "Off"
		case qwenMTP:
			return "MTP · 3 draft tokens"
		case ngram:
			return "N-gram · 3 draft tokens"
		default:
			return "Custom"
		}
	}
}
func (a *API) activeTrial(ctx context.Context, t target, s worker.Snapshot, job int64) (data, error) {
	var orig, overrides, report []byte
	var base sql.NullInt64
	e := a.DB.QueryRowContext(ctx, `SELECT n.report,n.recovery->'vllm_config',(n.recovery->'search'->>'baseline_id')::int,j.request_payload->'serving_overrides' FROM nightly_benchmarks n JOIN jobs j ON j.id=$1 WHERE n.model_provider_id=$2 AND n.enabled AND n.status='running' AND n.recovery->>'provider_id'=$3 AND j.environment='model-provider-benchmark' AND j.status IN('pending','running') AND j.request_payload->>'nightly'='true' AND j.request_payload->>'model_provider_id'=$4 AND j.request_payload->>'provider_id'=$3 AND j.request_payload->>'provider_session_id'=$5 AND coalesce(j.request_payload->>'recovery_fenced','false')!='true'`, job, t.Pair, strconv.FormatInt(t.Provider, 10), strconv.FormatInt(t.Pair, 10), s.ID).Scan(&report, &orig, &base, &overrides)
	if errors.Is(e, sql.ErrNoRows) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	var logs []any
	var from, to data
	if len(report) > 0 {
		if e = decode(report, &logs); e != nil {
			return nil, e
		}
	}
	if len(orig) > 0 {
		if e = decode(orig, &from); e != nil {
			return nil, e
		}
	}
	if len(overrides) > 0 {
		if e = decode(overrides, &to); e != nil {
			return nil, e
		}
	}
	id := base.Int64
	if id == 0 {
		id = baselineID(logs)
	}
	out := data{"baseline_id": nil, "changes": []data{}}
	if id == 0 {
		return out, nil
	}
	out["baseline_id"] = id
	current := worker.PublicServingSettings(data{"lane_config": data{"vllm_config": from}})
	changes := []data{}
	for _, k := range strings.Fields("max_num_seqs max_num_batched_tokens kv_cache_dtype enable_prefix_caching speculative_config") {
		if to[k] == nil {
			continue
		}
		before, after := trialValue(k, current[k]), trialValue(k, to[k])
		if after != nil && after != "Custom" && before != after {
			changes = append(changes, data{"parameter": k, "before": before, "after": after})
		}
	}
	out["changes"] = changes
	return out, nil
}
func (a *API) readStatus(ctx context.Context, t target, refresh bool, lengthID int64) (data, error) {
	now := time.Now()
	var s worker.Snapshot
	var e error
	if a.Registry != nil {
		s, _ = a.Registry.Snapshot(t.Provider)
	}
	runtime := runtimeData(s)
	sample, failed := a.observed(ctx, s, refresh)
	row, e := a.statusRow(ctx, t.Pair)
	if e != nil {
		return nil, e
	}
	row["workload_policy"], e = a.policy(ctx, &now)
	if e != nil {
		return nil, e
	}
	lane, e := servingLane(runtime, t.Name, "")
	if e != nil {
		return nil, e
	}
	current := worker.PublicServingSettings(lane)
	baseline := current
	if runtime["supports_nightly_gpu_budget"] == true && row["recovery_required"] != true && row["status"] != "preparing" && row["status"] != "running" {
		locks, e := a.lockIDs(ctx, t.Provider)
		if e != nil {
			return nil, e
		}
		selected := selectedLane(runtime, t.Name, locks)
		if selected != nil {
			baseline = worker.PublicServingSettings(selected)
		} else if c, e := a.temporaryLane(ctx, t, runtime); e == nil {
			baseline = worker.PublicServingSettings(data{"lane_config": c})
		}
	}
	var workload *snapshot
	var series string
	list, e := a.listWorkloads(ctx, t.Model)
	if e != nil {
		return nil, e
	}
	if id := str(row["workload_id"]); id != "" {
		meta, _, e := a.loadSnapshot(ctx, id, t.Model)
		if e != nil {
			return nil, e
		}
		workload = &meta
		optimizer := obj(row["optimizer"])
		source := obj(optimizer["source"])
		if str(source["username"]) != strings.TrimSpace(os.Getenv("LOGOS_NIGHTLY_REQUEST_USERNAME")) {
			source = nil
		}
		search, e := searchContext(baseline, runtime, meta, source, optimizer)
		if e != nil {
			return nil, e
		}
		series = str(search["series_key"])
		if !slices.ContainsFunc(list, func(s snapshot) bool { return s.ID == id }) {
			list = append(list, meta)
		}
	}
	row["model_id"], row["workloads"], row["plan"], row["active_trial"] = t.Model, list, []data{publicPlan(baselineSettings(baseline, workload))}, nil
	if row["status"] == "running" && row["recovery_required"] == true && s.ID != "" {
		if id := a.Registry.BenchmarkTrial(t.Provider, t.Name); id > 0 {
			row["active_trial"], e = a.activeTrial(ctx, t, s, id)
			if e != nil {
				return nil, e
			}
		}
	}
	var active bool
	if e = a.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'provider_id'=$1)`, strconv.FormatInt(t.Provider, 10)).Scan(&active); e != nil {
		return nil, e
	}
	row["worker_ready"] = s.ID != "" && runtime["supports_nightly_gpu_budget"] == true
	maintenance := active || row["recovery_required"] == true || slices.Contains([]string{"preparing", "running", "recovery_required"}, str(row["status"]))
	dep := deployment(sample, s.HasStatus || s.ID != "" && refresh && !failed, s.ID != "", failed, maintenance, s.Configured, t.Name, series, now)
	if !reflect.DeepEqual(dep["configuration"], baseline) {
		dep["series_key"] = nil
	}
	row["deployment"] = dep
	measurements, e := a.measurements(ctx, []int64{t.Pair})
	if e != nil {
		return nil, e
	}
	row["selection"] = summarize(measurements[t.Pair], str(row["workload_id"]), lengthID)
	w, e := a.readWindow(ctx)
	if e != nil {
		return nil, e
	}
	row["window"] = w
	row["timezone"] = w.Timezone
	row["max_maintenance_nodes"], e = nodeLimit()
	return row, e
}
func (a *API) status(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Pair    int64  `json:"model_provider_id"`
		Refresh bool   `json:"refresh_deployment"`
		Length  *int64 `json:"length_comparison_id"`
	}
	if !receive(w, r, &in) {
		return
	}
	if in.Pair <= 0 || in.Length != nil && *in.Length <= 0 {
		fail(w, 422, "Invalid model/provider pair or comparison ID")
		return
	}
	t, e := a.target(r.Context(), in.Pair)
	if errors.Is(e, sql.ErrNoRows) || e == nil && t.Kind != "logosnode" {
		fail(w, 400, "Nightly benchmarks require a Logos worker")
		return
	}
	if e != nil {
		fail(w, 503, "Benchmark storage unavailable")
		return
	}
	var id int64
	if in.Length != nil {
		id = *in.Length
	}
	row, e := a.readStatus(r.Context(), t, in.Refresh, id)
	if e != nil {
		fail(w, 503, "Benchmark status unavailable")
		return
	}
	reply(w, 200, row)
}
