package nightly

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"logos.local/orchestrator/worker"
)

var smPattern = regexp.MustCompile(`^([1-9][0-9]*)\.([0-9]+)$`)
var vllmVersion = regexp.MustCompile(`^v?([0-9]+)\.([0-9]+)\.([0-9]+)`)

func runtimeData(s worker.Snapshot) data {
	out := data{}
	for k, raw := range s.Runtime {
		var v any
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		if d.Decode(&v) == nil {
			out[k] = v
		}
	}
	return out
}

func nightlyChoices(model string, lane data, caps map[string]string, current data) data {
	out := data{}
	cfg := obj(lane["lane_config"])
	v := vllmVersion.FindStringSubmatch(str(lane["nightly_vllm_version"]))
	if cfg["vllm"] != true || v == nil || numeric(v[1]) == 0 && numeric(v[2]) < 26 {
		return out
	}
	minSM, minMinor := math.MaxInt, math.MaxInt
	for _, p := range strings.Split(str(cfg["gpu_devices"]), ",") {
		p = strings.TrimSpace(p)
		if _, e := strconv.ParseUint(p, 10, 64); e != nil {
			return out
		}
		cap := smPattern.FindStringSubmatch(caps[p])
		if cap == nil {
			return out
		}
		major, e := strconv.Atoi(cap[1])
		minor, e2 := strconv.Atoi(cap[2])
		if e != nil || e2 != nil {
			return out
		}
		if major < minSM || major == minSM && minor < minMinor {
			minSM, minMinor = major, minor
		}
	}
	blocked := stringValues(lane["nightly_blocked_vllm_fields"])
	if slices.ContainsFunc(blocked, func(s string) bool { return s != "enable_prefix_caching" }) {
		return out
	}
	back, cache, spec := str(current["attention_backend"]), str(current["kv_cache_dtype"]), str(current["speculative_config"])
	allowed := []string{""}
	if model == qwenMTPModel && minSM >= 8 {
		allowed = append(allowed, qwenMTP)
	}
	pp, ok := current["pipeline_parallel_size"]
	if (minSM > 7 || minSM == 7 && minMinor >= 5) && (!ok || numeric(pp) == 1) {
		allowed = append(allowed, ngram)
	}
	if back != "" && back != "TRITON_ATTN" && !(minSM >= 8 && (back == "FLASHINFER" || back == "FLASH_ATTN")) || cache != "" && cache != "auto" && !(minSM >= 8 && (cache == "fp8" || cache == "fp8_e4m3")) || !slices.Contains(allowed, spec) {
		return out
	}
	fpModels := []string{"Qwen/Qwen2.5-Coder-7B-Instruct-AWQ", "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ", qwenMTPModel}
	if slices.Contains(fpModels, model) && minSM >= 8 && current["dtype"] != "float32" && (back != "FLASH_ATTN" || minSM >= 9) {
		out["kv_cache_dtype"] = []string{"auto", "fp8"}
	}
	if _, isBool := current["enable_prefix_caching"].(bool); lane["nightly_prefix_caching_checked"] == true && !slices.Contains(blocked, "enable_prefix_caching") && isBool {
		out["enable_prefix_caching"] = []bool{false, true}
	}
	if len(allowed) > 1 {
		out["speculative_config"] = allowed
	}
	return out
}

func workerLimits(runtime data, model, laneID string, baseline data) (data, error) {
	lane, err := servingLane(runtime, model, laneID)
	if err != nil {
		return nil, err
	}
	cfg := obj(lane["lane_config"])
	if baseline != nil {
		copyCfg := data{}
		maps.Copy(copyCfg, cfg)
		copyCfg["vllm_config"] = baseline
		cfg = copyCfg
		copyLane := data{}
		maps.Copy(copyLane, lane)
		copyLane["lane_config"] = cfg
		delete(copyLane, "launch_settings")
		lane = copyLane
	}
	summary := obj(runtime["devices"])
	known := summary["nvidia_smi_available"] == true
	selectors := []string{str(runtime["gpu_devices"])}
	if lane["is_static"] == true {
		selectors = append(selectors, str(cfg["gpu_devices"]))
	}
	gpus := []data{}
	restrictions := data{}
	caps := map[string]string{}
	minMem := math.Inf(1)
	metalGPU := false
	for index, raw := range arr(summary["devices"]) {
		device := obj(raw)
		mem := numeric(device["memory_total_mb"])
		if device["kind"] == "metal" && mem > 0 {
			metalGPU = true
		}
		if device["kind"] != "nvidia" {
			continue
		}
		extra := obj(device["extra"])
		id := strconv.Itoa(index)
		if v, ok := extra["index"]; ok {
			id = fmt.Sprint(v)
		}
		if slices.ContainsFunc(selectors, func(value string) bool {
			return value == "none" || value != "" && !strings.EqualFold(value, "all") && !strings.EqualFold(value, "none") && !slices.Contains(strings.Split(value, ","), id)
		}) {
			continue
		}
		minMem = min(minMem, mem)
		name := str(device["name"])
		if name == "" {
			name = fmt.Sprintf("GPU %d", index)
		}
		cap := str(extra["compute_capability"])
		g := data{"name": name, "compute_capability": nil}
		if digits := smPattern.FindStringSubmatch(cap); digits != nil {
			g["compute_capability"] = cap
			if _, defined := extra["index"]; defined && device["health"] != "faulted" {
				caps[id] = cap
			}
			if numeric(digits[1]) < 8 {
				for _, b := range []string{"FLASHINFER", "FLASH_ATTN"} {
					restrictions[b] = fmt.Sprintf("%s requires Ampere or newer (SM 8.0+); %s reports SM %s.", b, name, cap)
				}
			}
		}
		gpus = append(gpus, g)
	}
	metal := summary["mode"] == "metal" && summary["telemetry_available"] == true && str(summary["degraded_reason"]) == "" && metalGPU && runtime["gpu_devices"] != "none"
	current := worker.PublicServingSettings(lane)
	out := data{"gpus": gpus, "gpu_count": nil, "gpu_memory_bytes": nil, "metal_batching": metal, "attention_backend_restrictions": restrictions, "current": current, "nightly_vllm_choices": data{}}
	if !math.IsInf(minMem, 1) && minMem > 0 {
		out["gpu_memory_bytes"] = int64(minMem * (1 << 20))
	}
	if known {
		out["gpu_count"] = len(gpus)
		if !metal {
			out["nightly_vllm_choices"] = nightlyChoices(model, lane, caps, current)
		}
	}
	return out, nil
}

func (a *API) manualLimits(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Pair int64 `json:"model_provider_id"`
	}
	if !receive(w, r, &p) {
		return
	}
	if p.Pair < 1 {
		fail(w, 422, "Invalid provider-model pair")
		return
	}
	t, e := a.target(r.Context(), p.Pair)
	if errors.Is(e, sql.ErrNoRows) {
		fail(w, 404, "Provider-model pair not found")
		return
	}
	if e != nil {
		fail(w, 503, "Benchmark database unavailable")
		return
	}
	s, e := a.Registry.Snapshot(t.Provider)
	if e != nil {
		fail(w, 503, "Worker is offline. Hardware limits are unavailable.")
		return
	}
	limits, e := workerLimits(runtimeData(s), t.Name, "", nil)
	if e != nil {
		fail(w, 409, e.Error())
		return
	}
	reply(w, 200, limits)
}
