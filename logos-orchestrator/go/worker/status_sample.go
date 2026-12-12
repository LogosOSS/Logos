package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

type telemetry = map[string]any

func section(row telemetry, key string) telemetry {
	value, _ := row[key].(map[string]any)
	return value
}

func fields(row telemetry, keys string) telemetry {
	out := telemetry{}
	for _, k := range strings.Fields(keys) {
		out[k] = row[k]
	}
	return out
}

func providerSignals(rt telemetry) telemetry {
	dev, cap, ram, disk := section(rt, "devices"), section(rt, "capacity"), section(rt, "host_memory"), section(rt, "disk")
	devices := []telemetry{}
	for _, gpu := range asPairs(dev["devices"]) {
		v := fields(gpu, "device_id name kind memory_used_mb memory_total_mb memory_free_mb utilization_percent temperature_celsius power_draw_watts health health_reason")
		v["index"] = section(gpu, "extra")["index"]
		if v["health"] == nil {
			v["health"] = "ok"
		}
		devices = append(devices, v)
	}
	out := fields(cap, "active_requests loaded_lane_count sleeping_lane_count cold_lane_count total_effective_vram_mb")
	out["lane_count"] = len(asPairs(rt["lanes"]))
	out["transport_connected"] = section(rt, "transport")["connected"] != false
	out["runtime_modes"] = []string{"vllm"}
	out["device_mode"], out["devices"], out["device_count"] = dev["mode"], devices, len(devices)
	out["nvidia_smi_available"] = dev["nvidia_smi_available"] == true
	out["telemetry_available"] = dev["telemetry_available"] == true || dev["telemetry_available"] == nil && out["nvidia_smi_available"] == true
	maps.Copy(out, fields(dev, "total_memory_mb used_memory_mb free_memory_mb gpu_faults"))
	for _, k := range []string{"total", "used", "available"} {
		out["host_ram_"+k+"_mb"] = ram[k+"_mb"]
	}
	if disk["source"] == "statvfs" && num(disk["total_mb"]) > 0 {
		for _, k := range []string{"total_mb", "used_mb", "free_mb", "path"} {
			out["disk_"+k] = disk[k]
		}
	}
	out["timestamp"], out["lane_transfers"] = rt["timestamp"], rt["lane_transfers"]
	return out
}

func p95Bucket(hist telemetry) any { return bucketQuantile(hist, .95) }
func bucketQuantile(hist telemetry, quantile float64) any {
	type bucket struct{ bound, count float64 }
	var buckets []bucket
	for k, v := range hist {
		bound, err := strconv.ParseFloat(k, 64)
		if err == nil && !math.IsNaN(bound) && bound >= 0 && num(v) >= 0 {
			buckets = append(buckets, bucket{bound, num(v)})
		}
	}
	slices.SortFunc(buckets, func(a, b bucket) int { return cmp.Compare(a.bound, b.bound) })
	if len(buckets) == 0 || buckets[len(buckets)-1].count <= 0 {
		return nil
	}
	want := buckets[len(buckets)-1].count * quantile
	var previous bucket
	for _, b := range buckets {
		if b.count >= want {
			if math.IsInf(b.bound, 1) {
				if previous.bound > 0 {
					return previous.bound
				}
				return nil
			}
			if b.count <= previous.count {
				return b.bound
			}
			return previous.bound + (b.bound-previous.bound)*(want-previous.count)/(b.count-previous.count)
		}
		previous = b
	}
	return nil
}

func laneSample(lane, profiles telemetry) telemetry {
	out := fields(lane, "model runtime_state sleep_state transition cold_marked gpu_devices effective_gpu_devices occupied_gpu_devices num_parallel active_requests effective_vram_mb reported_vram_mb pid_vram_mb device_vram_mb vram_source host_ram_mb host_ram_source")
	m := section(lane, "backend_metrics")
	maps.Copy(out, fields(m, "queue_waiting requests_running gpu_cache_usage_percent prefix_cache_hit_rate mtp_acceptance_rate mtp_acceptance_rate_per_position prompt_tokens_total generation_tokens_total ttft_histogram"))
	out["ttft_p95_seconds"] = p95Bucket(section(m, "ttft_histogram"))
	length := num(m["max_model_len"])
	if length <= 0 {
		length = num(lane["context_length"])
		if length == 4096 {
			length = 0
		}
	}
	if length <= 0 {
		name, _ := lane["model"].(string)
		p := section(profiles, name)
		length = num(p["calibration_max_model_len"])
		if length <= 0 {
			length = num(p["max_context_length"])
		}
	}
	if length > 0 {
		out["max_model_len"] = length
	}
	if state := lane["runtime_state"]; state == "running" || state == "loaded" || state == "sleeping" {
		raw := section(section(lane, "lane_config"), "vllm_config")["kv_cache_memory_bytes"]
		if b := sampleCacheBytes(raw); b > 0 {
			out["kv_cache_bytes_per_gpu"] = b
		}
	}
	return out
}

func sampleCacheBytes(raw any) int64 {
	if s, ok := raw.(string); ok {
		s = strings.TrimSpace(s)
		factor := float64(1)
		if len(s) > 0 {
			switch s[len(s)-1] {
			case 'K':
				factor = 1 << 10
			case 'M':
				factor = 1 << 20
			case 'G':
				factor = 1 << 30
			case 'k':
				factor = 1e3
			case 'm':
				factor = 1e6
			case 'g':
				factor = 1e9
			}
			if factor != 1 {
				s = s[:len(s)-1]
			}
		}
		return int64(num(s) * factor)
	}
	return int64(num(raw))
}

type modelCounters struct {
	values, histogram telemetry
	sums              map[string]float64
	counts            map[string]int
	drafted, accepted float64
}

func (m *modelCounters) add(lane telemetry) {
	state, _ := lane["runtime_state"].(string)
	v, metrics := m.values, section(lane, "backend_metrics")
	v["lane_count"] = num(v["lane_count"]) + 1
	switch state {
	case "running", "loaded", "sleeping", "cold", "starting", "error":
		k := state + "_lane_count"
		v[k] = num(v[k]) + 1
	}
	for _, k := range strings.Fields("active_requests effective_vram_mb host_ram_mb reported_vram_mb pid_vram_mb device_vram_mb") {
		v[k] = num(v[k]) + num(lane[k])
	}
	for _, k := range strings.Fields("queue_waiting requests_running") {
		v[k+"_current"] = num(v[k+"_current"]) + num(metrics[k])
	}
	for _, k := range strings.Fields("prompt_tokens_total generation_tokens_total") {
		if metrics[k] != nil {
			v[k] = num(v[k]) + num(metrics[k])
		}
	}
	for _, k := range strings.Fields("gpu_cache_usage_percent prefix_cache_hit_rate") {
		if metrics[k] != nil {
			m.sums[k] += num(metrics[k])
			m.counts[k]++
			v[k+"_avg"] = m.sums[k] / float64(m.counts[k])
		}
	}
	if n := metrics["gpu_cache_usage_percent"]; n != nil {
		v["gpu_cache_usage_percent_max"] = max(num(n), num(v["gpu_cache_usage_percent_max"]))
	}
	m.drafted += num(metrics["mtp_draft_tokens_total"])
	m.accepted += num(metrics["mtp_accepted_tokens_total"])
	if m.drafted > 0 {
		v["mtp_acceptance_rate_avg"] = m.accepted / m.drafted
	}
	for k, val := range section(metrics, "ttft_histogram") {
		m.histogram[k] = num(m.histogram[k]) + num(val)
	}
	v["ttft_histogram"] = m.histogram
}

func runtimeSample(rt telemetry) (telemetry, []telemetry) {
	lanes, models := telemetry{}, telemetry{}
	counters := map[string]*modelCounters{}
	loaded := map[string]telemetry{}
	for _, l := range asPairs(rt["lanes"]) {
		id, _ := l["lane_id"].(string)
		name, _ := l["model"].(string)
		if id != "" {
			lanes[id] = laneSample(l, section(rt, "model_profiles"))
		}
		if name != "" {
			m := counters[name]
			if m == nil {
				m = &modelCounters{values: telemetry{}, histogram: telemetry{}, sums: map[string]float64{}, counts: map[string]int{}}
				counters[name] = m
				models[name] = m.values
			}
			m.add(l)
		}
		for _, item := range asPairs(l["loaded_models"]) {
			n, _ := item["name"].(string)
			if n == "" {
				n = name
			}
			if n != "" && (loaded[n] == nil || num(item["size_vram"]) > num(loaded[n]["size_vram"])) {
				loaded[n] = telemetry{"name": n, "size": num(item["size"]), "size_vram": num(item["size_vram"])}
			}
		}
	}
	for _, m := range counters {
		m.values["ttft_p95_seconds"] = p95Bucket(m.histogram)
	}
	items := make([]telemetry, 0, len(loaded))
	for _, n := range slices.Sorted(maps.Keys(loaded)) {
		items = append(items, loaded[n])
	}
	return telemetry{"provider": providerSignals(rt), "models": models, "lanes": lanes}, items
}

// The status writer runs outside the socket receive loop and only retains the
// newest pending frame. Repeat-count updates on an unchanged runtime are sampled.
func (r *Registry) persistSample(ctx context.Context, s *session, raw map[string]json.RawMessage) error {
	if r.CalibrationDB == nil || len(raw) == 0 {
		return nil
	}
	var ts string
	_ = json.Unmarshal(raw["timestamp"], &ts)
	if ts != "" && ts == s.lastSampleStamp && time.Since(s.lastSample) < 5*time.Second {
		return nil
	}
	rt := telemetry{}
	for k, v := range raw {
		var field any
		if err := json.Unmarshal(v, &field); err != nil {
			return err
		}
		rt[k] = field
	}
	latencyErr := r.observeLatencies(ctx, s, rt)
	signals, loaded := runtimeSample(rt)
	dev, cap := section(rt, "devices"), section(rt, "capacity")
	used, total := num(dev["used_memory_mb"]), num(dev["total_memory_mb"])
	if used <= 0 {
		used = num(cap["total_effective_vram_mb"])
	}
	const mib = 1 << 20
	var totalBytes, freeBytes *int64
	if total > 0 {
		v := int64(total * mib)
		totalBytes = &v
	}
	if dev["telemetry_available"] == true || dev["nvidia_smi_available"] == true {
		v := int64(num(dev["free_memory_mb"]) * mib)
		freeBytes = &v
	} else if total > 0 {
		v := int64(max(0, total-used) * mib)
		freeBytes = &v
	}
	if freeBytes == nil && len(loaded) == 0 && used <= 0 {
		return nil
	}
	delete(rt, "model_profiles")
	payload, err := json.Marshal(rt)
	if err != nil {
		return err
	}
	sig, err := json.Marshal(signals)
	if err != nil {
		return err
	}
	items, err := json.Marshal(loaded)
	if err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil || ts == s.lastSampleStamp {
		at = time.Now().UTC()
	}
	_, err = r.CalibrationDB.ExecContext(ctx, `INSERT INTO provider_snapshots(provider_id,snapshot_ts,total_models_loaded,total_vram_used_bytes,total_memory_bytes,free_memory_bytes,loaded_models,snapshot_source,runtime_payload,scheduler_signals,poll_success)
	VALUES($1,$2,$3,$4,$5,$6,$7::jsonb,'logosnode-runtime',$8::jsonb,$9::jsonb,true)`, s.Provider, at, len(loaded), int64(used*mib), totalBytes, freeBytes, string(items), string(payload), string(sig))
	if err == nil {
		s.lastSampleStamp = ts
		s.lastSample = time.Now()
	}
	return errors.Join(latencyErr, err)
}
