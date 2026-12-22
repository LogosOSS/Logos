package nightly

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"
	"time"
)

func (a *API) measurement(ctx context.Context, pair, id int64) (measurement, error) {
	var m measurement
	var c, r []byte
	e := a.DB.QueryRowContext(ctx, "SELECT id,configuration,metrics,sample_size FROM model_provider_benchmarks WHERE model_provider_id=$1 AND id=$2", pair, id).Scan(&m.ID, &c, &r, &m.SampleSize)
	if errors.Is(e, sql.ErrNoRows) {
		return m, nil
	}
	if e != nil {
		return m, e
	}
	if e = decode(c, &m.Configuration); e == nil {
		e = decode(r, &m.Metrics)
	}
	return m, e
}
func baselineFingerprint(s, search data, settings runSettings, j, r, l data) (string, error) {
	cfg := obj(j["lane_config"])
	devices := obj(r["devices"])
	rows := arr(devices["devices"])
	version := str(r["version_checksum"])
	if version == "" || version == "unknown" {
		version = str(r["service_version"])
	}
	placement := l["occupied_gpu_devices"]
	if placement == nil || placement == "" {
		placement = l["effective_gpu_devices"]
	}
	if placement == nil || placement == "" {
		placement = cfg["gpu_devices"]
	}
	if settings.Workload == nil || s["last_run_date"] == nil || s["last_run_window_revision"] == nil || numeric(s["last_run_window_revision"]) != numeric(s["window_revision"]) || version == "" || str(l["nightly_vllm_version"]) == "" || str(l["nightly_engine_fingerprint"]) == "" || len(obj(cfg["vllm_config"])) == 0 || placement == nil || placement == "" || devices["telemetry_available"] != true && devices["nvidia_smi_available"] != true || len(rows) == 0 || str(devices["degraded_reason"]) != "" {
		return "", nil
	}
	hardware := []data{}
	for _, v := range rows {
		d := obj(v)
		if str(d["device_id"]) == "" || str(d["name"]) == "" || positive(d["memory_total_mb"]) == 0 {
			return "", nil
		}
		h := data{}
		for _, k := range []string{"device_id", "name", "kind", "health", "memory_total_mb"} {
			h[k] = d[k]
		}
		h["index"] = sub(d, "extra", "index")
		h["capability"] = sub(d, "extra", "compute_capability")
		hardware = append(hardware, h)
	}
	replay := publicPlan(settings)
	delete(replay, "serving_overrides")
	return digest(data{"measurement_engine": frozenReplayEngine, "date": s["last_run_date"], "window_revision": s["last_run_window_revision"], "series": search["series_key"], "replay": replay, "provider": j["provider_id"], "model": j["model"], "lane_id": j["lane_id"], "original_lane_config": cfg, "placement": placement, "worker_version": version, "worker_started": r["process_started_at"], "vllm_version": l["nightly_vllm_version"], "engine_settings": l["nightly_engine_fingerprint"], "devices": hardware})
}
func isEligible(m, b measurement, frozen bool) bool {
	if m.ID == 0 || b.ID == 0 {
		return false
	}
	if frozen {
		return len(compare(m, b, false, false).issues) == 0
	}
	return m.complete() && b.complete() && m.SampleSize == b.SampleSize && len(latencyIssues(m, b)) == 0
}
func reusable(m measurement, search data, s runSettings, current data) bool {
	n := obj(m.Configuration["nightly"])
	if !sameJSON(sub(m.Configuration, "workload", "coding_checks"), search["coding_checks"]) {
		return false
	}
	return m.ID > 0 && str(search["baseline_key"]) != "" && n["baseline_key"] == search["baseline_key"] && int64(numeric(n["baseline_id"])) == m.ID && n["selection_source"] == "baseline" && n["parameters"] != nil && len(obj(n["parameters"])) == 0 && positive(n["measurement_seconds"]) > 0 && n["series_key"] == search["series_key"] && s.Workload != nil && sub(m.Configuration, "workload", "id") == *s.Workload && m.SampleSize == s.Samples && equal(obj(m.Configuration["serving"]), current) && isEligible(m, m, true)
}
func qualifiedAdoption(b, trial, confirm measurement, search data) data {
	if !sameJSON(sub(b.Configuration, "workload", "coding_checks"), search["coding_checks"]) {
		return nil
	}
	if !isEligible(b, b, true) || sub(b.Configuration, "nightly", "selection_policy") != selectionPolicy || sub(b.Configuration, "nightly", "series_key") != search["series_key"] || sub(b.Configuration, "workload", "id") != search["workload_id"] || trial.ID == b.ID || confirm.ID == b.ID || confirm.ID == trial.ID {
		return nil
	}
	for _, m := range []measurement{trial, confirm} {
		if int64(numeric(sub(m.Configuration, "nightly", "baseline_id"))) != b.ID || !isEligible(m, b, true) {
			return nil
		}
	}
	params := obj(sub(confirm.Configuration, "nightly", "parameters"))
	if len(params) == 0 || !equal(params, obj(sub(trial.Configuration, "nightly", "parameters"))) {
		return nil
	}
	for k, v := range params {
		if !slices.Contains(variedKeys, k) {
			return nil
		}
		switch k {
		case "max_num_seqs", "max_num_batched_tokens":
			if n, ok := whole(v); !ok || n <= 0 || k == "max_num_seqs" && n > 65536 {
				return nil
			}
		case "kv_cache_dtype":
			if v != "auto" && v != "fp8" {
				return nil
			}
		case "enable_prefix_caching":
			if _, ok := v.(bool); !ok {
				return nil
			}
		case "speculative_config":
			if !slices.Contains([]string{"", qwenMTP, ngram}, str(v)) {
				return nil
			}
		}
	}
	return data{"benchmark_id": confirm.ID, "confirmation_benchmark_id": confirm.ID, "trial_benchmark_id": trial.ID, "baseline_id": b.ID, "workload_id": search["workload_id"], "parameters": params, "selection_policy": selectionPolicy, "median_latency_ms": confirm.latency("p50"), "baseline_median_latency_ms": b.latency("p50"), "p95_latency_ms": confirm.latency("p95"), "baseline_p95_latency_ms": b.latency("p95"), "throughput": optional(confirm.rate()), "baseline_throughput": optional(b.rate())}
}
func measureResult(m, b measurement) data {
	if m.ID == 0 {
		return nil
	}
	n := obj(m.Configuration["nightly"])
	original := obj(n["original"])
	changes := []data{}
	for _, key := range variedKeys {
		if v, ok := obj(n["parameters"])[key]; ok && !sameJSON(v, original[key]) {
			changes = append(changes, data{"parameter": key, "before": original[key], "after": v})
		}
	}
	out := data{"benchmark_id": m.ID, "baseline_id": n["baseline_id"], "baseline_throughput": optional(b.rate()), "workload_id": sub(m.Configuration, "workload", "id"), "throughput": optional(m.rate()), "changes": changes}
	if n["selection_policy"] == selectionPolicy {
		out["selection_policy"] = selectionPolicy
		out["median_latency_ms"], out["p95_latency_ms"] = optional(m.latency("p50")), optional(m.latency("p95"))
		out["baseline_median_latency_ms"], out["baseline_p95_latency_ms"] = optional(b.latency("p50")), optional(b.latency("p95"))
	}
	return out
}
func (x *execution) checkEnvironment(ctx context.Context, s, search data, settings runSettings, expected data) (bool, error) {
	return x.matchesEnvironment(ctx, s, search, settings, expected, false)
}
func (x *execution) matchesEnvironment(ctx context.Context, s, search data, settings runSettings, expected data, recheck bool) (bool, error) {
	if search == nil {
		return !recheck, nil
	}
	snap, e := x.api.Registry.Snapshot(x.target.Provider)
	if e != nil || str(search["worker_session"]) != "" && snap.ID != str(search["worker_session"]) {
		return false, e
	}
	if str(search["baseline_key"]) == "" && !recheck {
		if !samePlacement(search, x.journal, runtimeData(snap)) {
			delete(search, "recheck_devices")
		}
		return true, nil
	}
	if recheck && (!snap.HasStatus || sub(runtimeData(snap), "node_health", "healthy") == false || x.api.Registry.IsCordoned(x.target.Provider)) {
		return false, nil
	}
	r, e := x.call(ctx, "get_runtime", nil)
	if e != nil {
		return false, e
	}
	after, err := x.api.Registry.Snapshot(x.target.Provider)
	if err != nil || snap.ID != after.ID {
		return false, err
	}
	l := laneNamed(r, str(x.journal["lane_id"]))
	if recheck && (!healthyRuntime(r) || !idleForRecovery(x.journal, r)) {
		return false, nil
	}
	cfg := maps.Clone(obj(x.journal["lane_config"]))
	cfg["vllm_config"] = expected
	if l["model"] != x.target.Name || !sameJSON(l["lane_config"], cfg) {
		return false, nil
	}
	if str(search["baseline_key"]) == "" {
		return samePlacement(search, x.journal, r), nil
	}
	key, e := baselineFingerprint(s, search, settings, x.journal, r, l)
	return key == str(search["baseline_key"]), e
}
func (x *execution) search(ctx context.Context, s, r, l, limits data) (*snapshot, data, []data, error) {
	var meta snapshot
	var source data
	var e error
	if owner := sourceUsername(); owner != "" {
		meta, source, e = x.api.frozenFor(ctx, x.target, time.Now())
		if e != nil {
			return nil, nil, nil, e
		}
		if str(s["workload_id"]) != meta.ID {
			n, e := x.api.DB.ExecContext(ctx, "UPDATE nightly_benchmarks SET workload_id=$2 WHERE model_provider_id=$1 AND enabled AND status IN('running','preparing')", x.pair, meta.ID)
			if e != nil {
				return nil, nil, nil, e
			}
			count, e := n.RowsAffected()
			if e != nil || count != 1 {
				return nil, nil, nil, stopped("disabled")
			}
		}
	} else if id := str(s["workload_id"]); id != "" {
		meta, _, e = x.api.loadSnapshot(ctx, id, x.target.Model)
		if e != nil {
			return nil, nil, nil, e
		}
	} else {
		key, e := digest([]any{x.journal["lane_config"], l["nightly_engine_fingerprint"], l["nightly_vllm_version"]})
		if e != nil {
			return nil, nil, nil, e
		}
		x.journal["trial_start_key"] = key
		hist := obj(sub(s, "optimizer", "nightly_session", "default_dataset_trials"))
		var prev []data
		if hist["start_key"] == key {
			for _, v := range arr(hist["parameters"]) {
				prev = append(prev, obj(v))
			}
		}
		return nil, nil, prev, nil
	}
	search, e := searchContext(obj(limits["current"]), r, meta, source, obj(s["optimizer"]))
	if e != nil {
		return nil, nil, nil, e
	}
	tuning := tuning(limits)
	base := data{}
	for _, k := range variedKeys {
		base[k] = tuning[k]
	}
	search["adaptive_baseline"] = base
	seen := []data{{}}
	if equal(obj(sub(search, "state", "adaptive_baseline")), base) {
		search["refinements"] = maps.Clone(obj(sub(search, "state", "refinements")))
		for _, v := range arr(sub(search, "state", "attempted_parameters")) {
			seen = append(seen, obj(v))
		}
	}
	search["attempted"] = seen
	worker, e := x.api.Registry.Snapshot(x.target.Provider)
	if e != nil {
		return nil, nil, nil, e
	}
	search["worker_session"] = worker.ID
	search["recheck_devices"] = l["occupied_gpu_devices"]
	key, e := baselineFingerprint(s, search, baselineSettings(nil, &meta), x.journal, r, l)
	if e != nil {
		return nil, nil, nil, e
	}
	search["baseline_key"] = nil
	if key != "" {
		search["baseline_key"] = key
	}
	search["baseline_id"] = sub(s, "optimizer", "nightly_session", "baseline_id")
	x.journal["search"] = search
	return &meta, search, seen, nil
}
