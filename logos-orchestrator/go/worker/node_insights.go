package worker

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
	"logos.local/orchestrator/profiles"
)

type insightProfile struct {
	values map[string]any
	at     *time.Time
	slice  *int
}
type insightData struct {
	sources     map[string]string
	catalog     map[string]int64
	profiles    map[string]insightProfile
	calibrating bool
	platform    string // the platform stored last: cuda, metal or empty
}

func (p Postgres) insights(ctx context.Context, id int64, extra []string) (insightData, error) {
	out := insightData{sources: map[string]string{}, catalog: map[string]int64{}, profiles: map[string]insightProfile{}}
	if e := p.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM maintenance_calibration WHERE provider_id=$1)`, id).Scan(&out.calibrating); e != nil {
		return out, e
	}
	if e := p.DB.QueryRowContext(ctx, `SELECT coalesce(node_platform,'') FROM providers WHERE id=$1`, id).Scan(&out.platform); e != nil && !errors.Is(e, sql.ErrNoRows) {
		return out, e
	}
	values, e := (profiles.Store{DB: p.DB}).Load(ctx, id, nil)
	if e != nil {
		return out, e
	}
	rows, e := p.DB.QueryContext(ctx, `SELECT p.model_name,c.calibrated_at,p.slice_gpu_count FROM model_profiles p LEFT JOIN model_calibrations c ON c.id=p.calibration_id WHERE p.provider_id=$1`, id)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var name string
		var prof insightProfile
		if e = rows.Scan(&name, &prof.at, &prof.slice); e != nil {
			rows.Close()
			return out, e
		}
		if raw, ok := values[name]; ok {
			prof.values = make(map[string]any, len(raw))
			for k, v := range raw {
				var x any
				if e = json.Unmarshal(v, &x); e != nil {
					rows.Close()
					return out, e
				}
				prof.values[k] = x
			}
			out.profiles[name] = prof
			extra = append(extra, name)
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	rows, e = p.DB.QueryContext(ctx, `SELECT model_name,source FROM node_model_config WHERE provider_id=$1`, id)
	if e != nil {
		return out, e
	}
	for rows.Next() {
		var name, src string
		if e = rows.Scan(&name, &src); e != nil {
			rows.Close()
			return out, e
		}
		out.sources[name] = src
		extra = append(extra, name)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return out, e
	}
	rows, e = p.DB.QueryContext(ctx, `SELECT id,name FROM models WHERE name=ANY($1)`, pq.Array(extra))
	if e != nil {
		return out, e
	}
	defer rows.Close()
	for rows.Next() {
		var model int64
		var name string
		if e = rows.Scan(&model, &name); e != nil {
			return out, e
		}
		out.catalog[name] = model
	}
	return out, rows.Err()
}

var placementKeys = []string{"tensor_parallel_size", "kv_cache_memory_bytes", "max_model_len"}
var servingKeys = []string{"pipeline_parallel_size", "attention_backend", "kv_cache_dtype", "max_num_seqs", "max_num_batched_tokens", "enable_prefix_caching", "gpu_memory_utilization", "quantization", "dtype", "enforce_eager", "disable_custom_all_reduce", "hf_overrides"}

func pickValues(obj map[string]any, keys []string) map[string]any {
	result := map[string]any{}
	for _, k := range keys {
		if v := obj[k]; v != nil && v != "" {
			result[k] = v
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}
func asPairs(v any) []map[string]any {
	out := []map[string]any{}
	items, _ := v.([]any)
	for _, v := range items {
		if p, ok := v.(map[string]any); ok {
			out = append(out, p)
		}
	}
	return out
}
func num(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case json.Number:
		n, _ := x.Float64()
		return n
	case string:
		n, _ := strconv.ParseFloat(x, 64)
		return n
	}
	return 0
}
func calibrationMax(p map[string]any) float64 {
	n := num(p["max_context_length"])
	for _, kv := range asPairs(p["kv_cache_to_max_model_len_pairs"]) {
		if num(kv["kv_mb"]) > 0 {
			n = max(n, num(kv["max_model_len"]))
		}
	}
	return n
}
func expectedPlacement(p map[string]any) map[string]any {
	upper := num(p["max_kv_cache_mb"])
	if p["residency_source"] != "calibrated" || p["calibration_unsupported"] == true || upper <= 0 {
		return nil
	}
	result := map[string]any{"tensor_parallel_size": max(1, int(num(p["tensor_parallel_size"]))), "kv_cache_memory_bytes": fmt.Sprintf("%.0fM", math.RoundToEven(upper))}
	limit := 0.
	for _, point := range asPairs(p["kv_cache_to_max_model_len_pairs"]) {
		kv, haveKV := point["kv_mb"].(float64)
		length, haveLen := point["max_model_len"].(float64)
		if haveKV && haveLen && kv <= upper+1e-6 && length == math.Trunc(length) {
			limit = max(limit, length)
		}
	}
	if limit == 0 {
		limit = num(p["calibration_max_model_len"])
	}
	if limit > 0 {
		result["max_model_len"] = int(limit)
	}
	if v := num(p["min_kv_cache_mb"]); v > 0 && v < upper {
		result["kv_min_mb"] = math.RoundToEven(v)
	}
	return result
}
func calibrationResult(p map[string]any, tp int, active bool, eager string) map[string]any {
	pairs := []map[string]any{}
	for _, v := range asPairs(p["kv_cache_to_max_model_len_pairs"]) {
		one := map[string]any{"kv_mb": v["kv_mb"], "max_model_len": v["max_model_len"], "measured": true}
		if v["parallelity"] != nil {
			one["parallelity"] = v["parallelity"]
		}
		pairs = append(pairs, one)
	}
	return map[string]any{"tp": tp, "active": active, "base_residency_mb": p["base_residency_mb"], "loaded_vram_mb": p["loaded_vram_mb"], "measured_kv_mb": p["calibrated_kv_mb"], "kv_min_mb": p["min_kv_cache_mb"], "kv_max_mb": p["max_kv_cache_mb"], "pairs": pairs, "cold_load_time_s": p["cold_load_time_s"], "wake_from_sleep_time_s": p["wake_from_sleep_time_s"], "enforce_eager": p[eager]}
}
func (p insightProfile) view() map[string]any {
	v := p.values
	status := "not_calibrated"
	var reason any
	if v["calibration_unsupported"] == true {
		status, reason = "unsupported", v["calibration_unsupported_reason"]
	}
	if v["residency_source"] != "calibrated" {
		return map[string]any{"status": status, "reason": reason, "results": []any{}}
	}
	if status != "unsupported" {
		status = "calibrated"
		if v["calibration_stale"] == true {
			status = "outdated"
		}
	}
	active := max(1, int(num(v["tensor_parallel_size"])))
	results := []map[string]any{}
	for _, m := range asPairs(v["calibrations_by_tp"]) {
		raw, ok := m["tp"].(float64)
		tp := int(raw)
		if !ok || float64(tp) != raw || p.slice != nil && *p.slice > 0 && tp > *p.slice && tp != active {
			continue
		}
		results = append(results, calibrationResult(m, tp, tp == active, "enforce_eager"))
	}
	slices.SortFunc(results, func(a, b map[string]any) int { return cmp.Compare(a["tp"].(int), b["tp"].(int)) })
	if len(results) == 0 {
		results = append(results, calibrationResult(v, active, true, "enforce_eager_at_calibration"))
	}
	return map[string]any{"status": status, "reason": reason, "calibrated_at": p.at, "stale": status == "outdated", "context_limit": v["max_context_length"], "results": results}
}

// deviceModeOf is the platform the worker reports: nvidia, metal, derived or none.
func deviceModeOf(rt map[string]json.RawMessage) any {
	var devices struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(rt["devices"], &devices) != nil || devices.Mode == "" {
		return nil
	}
	return devices.Mode
}

func gpuInsights(rt map[string]json.RawMessage) []map[string]any {
	var devices struct {
		Devices []map[string]any `json:"devices"`
	}
	_ = json.Unmarshal(rt["devices"], &devices)
	out := []map[string]any{}
	for i, d := range devices.Devices {
		if d == nil {
			continue
		}
		extra, _ := d["extra"].(map[string]any)
		idx := extra["index"]
		if idx == nil {
			idx = i
		}
		out = append(out, map[string]any{"index": idx, "name": d["name"], "total_mb": d["memory_total_mb"], "used_mb": d["memory_used_mb"]})
	}
	return out
}
func (o Operations) nodeInsights(w http.ResponseWriter, q *http.Request) {
	var in struct {
		Provider  *int64 `json:"provider_id"`
		LaneModel string `json:"lane_model"`
	}
	if !o.read(w, q, &in) {
		return
	}
	if in.Provider == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider ID"})
		return
	}
	id := *in.Provider
	ctx := q.Context()
	cfg, e := o.Store.Config(ctx, id)
	if errors.Is(e, sql.ErrNoRows) {
		opError(w, 404, fmt.Sprintf("Provider %d not found", id))
		return
	}
	if e != nil {
		opError(w, 503, "Provider database unavailable")
		return
	}
	var entries []ConfigEntry
	if json.Unmarshal(cfg.Entries, &entries) != nil {
		opError(w, 503, "Worker configuration unavailable")
		return
	}
	r := o.Registry
	r.mu.Lock()
	s, e := r.active(id)
	online := e == nil
	supports := map[string]bool{"sync_node_config": false, "validate_node_config": false}
	var rt map[string]json.RawMessage
	reported := map[string]bool{}
	planned := map[string]any{}
	if online {
		for a := range supports {
			supports[a] = s.actions[a]
		}
		rt = s.Runtime
		for _, names := range [][]string{s.Capabilities, s.Configured} {
			for _, model := range names {
				reported[model] = true
			}
		}
		if in.LaneModel != "" {
			if p := manualPlan(s, in.LaneModel, 0); p != nil {
				planned, _ = p.params["vllm_config"].(map[string]any)
			}
		}
	}
	r.mu.Unlock()
	state, e := o.Store.insights(ctx, id, slices.Collect(maps.Keys(reported)))
	if e != nil {
		opError(w, 503, "Node insights unavailable")
		return
	}
	var live map[string]map[string]any
	_ = json.Unmarshal(rt["model_profiles"], &live)
	var lanes []map[string]any
	_ = json.Unmarshal(rt["lanes"], &lanes)
	current := map[string]map[string]any{}
	running := map[string]map[string]any{}
	serving := map[string]bool{}
	for _, l := range lanes {
		model, _ := l["model"].(string)
		if model == "" {
			continue
		}
		ready := (l["runtime_state"] == "loaded" || l["runtime_state"] == "running") && l["sleep_state"] != "sleeping"
		if _, ok := current[model]; !ok || ready && !serving[model] {
			current[model] = PublicServingSettings(l)
			serving[model] = ready
		}
		if _, exists := running[model]; !exists && (l["runtime_state"] == "loaded" || l["runtime_state"] == "running" || l["runtime_state"] == "sleeping") {
			cfg, _ := l["lane_config"].(map[string]any)
			running[model], _ = cfg["vllm_config"].(map[string]any)
		}
	}
	var bench map[string]map[string]any
	if o.BenchmarkInsights != nil {
		bench, e = o.BenchmarkInsights(ctx, id, current)
		if e != nil {
			opError(w, 503, "Benchmark results unavailable")
			return
		}
	}
	names := []string{}
	configured := map[string]ConfigEntry{}
	for _, entry := range entries {
		names = append(names, entry.Model)
		configured[entry.Model] = entry
	}
	extra := maps.Clone(reported)
	for name, p := range state.profiles {
		if p.values["residency_source"] == "calibrated" || p.values["calibration_unsupported"] == true {
			extra[name] = true
		}
	}
	for _, n := range slices.Sorted(maps.Keys(extra)) {
		if _, ok := configured[n]; !ok {
			names = append(names, n)
		}
	}
	models := []map[string]any{}
	for _, n := range names {
		row, ok := configured[n]
		merged := map[string]any{}
		maps.Copy(merged, row.Overrides)
		maps.Copy(merged, row.Capability)
		placed := pickValues(merged, placementKeys)
		complete := len(placed) == len(placementKeys)
		if !complete {
			placed = nil
		}
		maps.Copy(merged, row.Overrides)
		p := state.profiles[n]
		effective := map[string]any{}
		maps.Copy(effective, p.values)
		maps.Copy(effective, live[n])
		floor := int(max(0., min(1., num(effective["min_context_fraction"]))) * calibrationMax(effective))
		out := map[string]any{"model_name": n, "model_id": nil, "reported": reported[n], "row": ok, "source": nil, "configured": complete, "placement": placed, "configured_kv": merged["kv_cache_memory_bytes"], "configured_context": merged["max_model_len"], "min_context_tokens": floor, "running": pickValues(running[n], placementKeys), "expected": nil, "running_settings": pickValues(running[n], servingKeys), "calibration": p.view(), "benchmark": bench[n], "calibrating": state.calibrating}
		if src, ok := state.sources[n]; ok {
			out["source"] = src
		}
		if mid, ok := state.catalog[n]; ok {
			out["model_id"] = mid
		}
		if !complete {
			out["expected"] = expectedPlacement(p.values)
		}
		if n == in.LaneModel {
			kv := out["configured_kv"]
			if v, ok := kv.(string); ok {
				kv = strings.ToUpper(strings.TrimSpace(v))
			}
			if kv == nil || kv == "" {
				kv = planned["kv_cache_memory_bytes"]
			}
			out["manual_lane_default_kv_bytes"] = insightCache(kv)
			out["manual_lane_default_context"] = out["configured_context"]
			if out["configured_context"] == nil || out["configured_context"] == "" {
				out["manual_lane_default_context"] = planned["max_model_len"]
			}
		}
		models = append(models, out)
	}
	writeJSON(w, 200, map[string]any{"provider_id": id, "worker": map[string]any{"online": online, "supports_actions": supports, "config_revision": cfg.Revision, "device_mode": deviceModeOf(rt), "platform": platformFor(rt, state.platform)}, "gpus": gpuInsights(rt), "models": models})
}
