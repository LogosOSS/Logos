package nightly

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/internal/pythonjson"
	"logos.local/orchestrator/worker"
)

var cacheTypes = strings.Fields("float16 bfloat16 float32 fp8 fp8_e4m3 fp8_e5m2 fp8_inc fp8_ds_mla fp8_e4m3fn fp8_e4m3fnuz nvfp4 turboquant_k8v4 turboquant_4bit_nc turboquant_k3v4_nc turboquant_3bit_nc")

func sampleTime(runtime data) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, str(runtime["timestamp"]))
	return t
}
func deployment(r data, readyStatus, online, failed, maintenance bool, configured []string, model, series string, now time.Time) data {
	observed := sampleTime(r)
	status := ""
	age, e := strconv.Atoi(setting("LOGOSNODE_STATS_STALE_AFTER_SECONDS", "30"))
	if e != nil {
		age = 30
	}
	lanes, ok := r["lanes"].([]any)
	switch {
	case !online:
		status = "offline"
	case failed:
		status = "unreachable"
	case !readyStatus || observed.IsZero() || !ok:
		status = "waiting"
	case now.Sub(observed).Abs() > time.Duration(age)*time.Second:
		status = "stale"
	}
	matching, ready := []data{}, []data{}
	if status == "" {
		for _, v := range lanes {
			lane := obj(v)
			if lane["model"] == model {
				matching = append(matching, lane)
				if serving(lane) && lane["transition"] == nil {
					ready = append(ready, lane)
				}
			}
		}
	}
	rendered := matching
	if len(ready) > 0 {
		rendered = ready
	}
	replicas := []data{}
	dtypes := map[string]bool{}
	settings := data{}
	mixed := false
	for i, l := range rendered {
		current := worker.PublicServingSettings(l)
		if i == 0 {
			settings = current
		} else if !reflect.DeepEqual(settings, current) {
			mixed = true
		}
		dtype := str(sub(l, "backend_metrics", "resolved_kv_cache_dtype"))
		replica := data{"lane_id": l["lane_id"], "configuration": current}
		if occupied := strings.TrimSpace(str(l["occupied_gpu_devices"])); occupied != "" {
			replica["occupied_gpu_devices"] = occupied
		}
		if slices.Contains(cacheTypes, dtype) {
			replica["resolved_kv_cache_dtype"] = dtype
		} else {
			dtype = ""
		}
		dtypes[dtype] = true
		replicas = append(replicas, replica)
	}
	known := len(dtypes)
	if dtypes[""] {
		known--
	}
	if known > 1 {
		mixed = true
	}
	var state any
	if len(matching) > 0 {
		state = matching[0]["runtime_state"]
		for _, l := range matching[1:] {
			if !reflect.DeepEqual(state, l["runtime_state"]) {
				state = nil
				break
			}
		}
	}
	if status == "" {
		switch {
		case len(ready) > 0:
			status = "active"
			state = ready[0]["runtime_state"]
		case len(matching) == 0:
			if v := obj(sub(r, "configured_vllm_by_model", model)); v != nil {
				settings = worker.PublicServingSettings(data{"lane_config": data{"vllm_config": v}})
			}
			status = "no_lane"
			if len(settings) > 0 || slices.Contains(configured, model) {
				status = "configured"
			}
		case slices.ContainsFunc(matching, func(l data) bool { return l["transition"] != nil }):
			status = "transitioning"
		case !slices.ContainsFunc(matching, func(l data) bool { return l["sleep_state"] != "sleeping" && l["runtime_state"] != "sleeping" }):
			status = "sleeping"
		case slices.Contains([]string{"starting", "stopped", "error", "cold"}, str(state)):
			status = str(state)
		default:
			status = "not_ready"
		}
	}
	out := data{"available": len(ready) > 0, "status": status, "active_replicas": len(ready), "replicas": replicas, "mixed_configuration": mixed, "observed_at": nil, "lane_state": state, "maintenance": maintenance, "series_key": nil, "configuration": data{}, "configured_settings": data{}}
	if !observed.IsZero() {
		out["observed_at"] = isoTime(observed)
	}
	if !mixed {
		if len(ready) > 0 {
			out["configuration"] = settings
			if series != "" && !maintenance {
				out["series_key"] = series
			}
			if len(dtypes) == 1 && !dtypes[""] {
				for dtype := range dtypes {
					out["resolved_kv_cache_dtype"] = dtype
				}
			}
		} else {
			out["configured_settings"] = settings
		}
	}
	return out
}
func isoTime(t time.Time) string {
	layout := "2006-01-02T15:04:05"
	if t.Nanosecond() != 0 {
		layout += ".000000"
	}
	return t.Format(layout + "-07:00")
}
func digest(v any) (string, error) {
	b, e := json.Marshal(v)
	if e != nil {
		return "", e
	}
	s, e := pythonjson.Format(b, true)
	if e != nil {
		return "", e
	}
	hash := sha256.Sum256([]byte(s))
	return hex.EncodeToString(hash[:]), nil
}

const frozenReplayEngine = "logos-frozen-replay-v1"

func searchContext(current, runtime data, meta snapshot, source, previous data) (data, error) {
	settings := maps.Clone(current)
	if settings == nil {
		settings = data{}
	}
	for _, k := range []string{"max_num_seqs", "max_num_batched_tokens", "command"} {
		delete(settings, k)
	}
	switch str(settings["kv_cache_dtype"]) {
	case "", "auto":
		settings["kv_cache_dtype"] = ""
	case "fp8_e4m3":
		settings["kv_cache_dtype"] = "fp8"
	}
	if str(settings["speculative_config"]) == "" {
		delete(settings, "speculative_config")
	}
	devices := runtime["devices"]
	var rows []any
	recognized := false
	switch x := devices.(type) {
	case map[string]any:
		rows = arr(x["devices"])
		recognized = true
	case []any:
		rows = x
		recognized = true
	}
	if recognized {
		masked := make([]data, 0, len(rows))
		for _, v := range rows {
			row := data{}
			for _, k := range strings.Fields("uuid name kind index total_memory_mb memory_total_mb total_memory_bytes") {
				row[k] = obj(v)[k]
			}
			masked = append(masked, row)
		}
		devices = masked
	}
	version := runtime["version_checksum"]
	if version == nil || version == "" {
		version = runtime["service_version"]
	}
	identity := data{"measurement_engine": frozenReplayEngine, "serving": settings, "devices": devices, "worker_version": version, "profile": data{"concurrency": 4, "transport": "streaming", "output_limits": "source_requests"}}
	if source != nil {
		identity["source"] = data{"username": source["username"], "user_id": source["user_id"]}
	}
	environment, e := digest(identity)
	if e != nil {
		return nil, e
	}
	if len(meta.coding) > 0 {
		identity["coding_checks"] = meta.coding
	}
	identity["workload"] = meta.ID
	series, e := digest(identity)
	if e != nil {
		return nil, e
	}
	same, policy := str(previous["series_key"]) == series, previous["selection_policy"] == selectionPolicy
	state := data{}
	if same && policy {
		maps.Copy(state, previous)
	}
	if same && previous["production_adoption"] != nil {
		state["production_adoption"] = previous["production_adoption"]
	}
	if !same && policy && source != nil && previous["environment_key"] == environment {
		best := obj(previous["best_parameters"])
		if best == nil {
			best = data{}
		}
		state["best_parameters"] = best
	}
	state["selection_policy"], state["environment_key"], state["series_key"], state["workload_id"] = selectionPolicy, environment, series, meta.ID
	if source != nil {
		state["source"] = identity["source"]
	}
	search := data{"state": state, "series_key": series, "reference_id": state["reference_id"], "workload_id": meta.ID, "source_selection": source, "workload": data{"id": meta.ID, "name": meta.Name, "request_count": meta.Count, "provenance": meta.Provenance}}
	if len(meta.coding) > 0 {
		search["coding_checks"] = meta.coding
	}
	return search, nil
}
func (a *API) observed(ctx context.Context, s worker.Snapshot, refresh bool) (data, bool) {
	baseline := runtimeData(s)
	if s.ID == "" {
		return baseline, false
	}
	var fresh data
	if refresh {
		limited, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		v, e := a.command(limited, s.Provider, "get_runtime", nil)
		if e != nil {
			return baseline, true
		}
		fresh = v
	}
	snap, e := a.Registry.Snapshot(s.Provider)
	if e != nil || snap.ID != s.ID {
		return baseline, refresh
	}
	baseline = runtimeData(snap)
	a.rotation.mu.Lock()
	defer a.rotation.mu.Unlock()
	if a.rotation.probed == nil {
		a.rotation.probed = map[int64]observation{}
	}
	prev := a.rotation.probed[s.Provider]
	if prev.session != s.ID {
		prev = observation{}
	}
	if fresh != nil && (prev.runtime == nil || sampleTime(fresh).After(sampleTime(prev.runtime))) {
		prev = observation{s.ID, fresh}
	}
	if prev.runtime != nil && sampleTime(prev.runtime).After(sampleTime(baseline)) {
		a.rotation.probed[s.Provider] = prev
		return prev.runtime, false
	}
	delete(a.rotation.probed, s.Provider)
	return baseline, false
}

type observation struct {
	session string
	runtime data
}
