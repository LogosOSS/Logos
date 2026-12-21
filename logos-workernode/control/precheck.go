package main

import (
	"context"
	"math/bits"
	"slices"
	"strings"
)

func planRevision(args []string) string {
	revision := ""
	for i := 0; i < len(args); i++ {
		if args[i] == "--revision" && i+1 < len(args) {
			i++
			revision = args[i]
		} else if v, ok := strings.CutPrefix(args[i], "--revision="); ok {
			revision = v
		}
	}
	return revision
}

func feasibleTP(weights int, available float64, hardware, configured int, kv float64, heads int) any {
	candidates := []int{}
	for n := 1; n <= hardware; n *= 2 {
		candidates = append(candidates, n)
	}
	if configured > 0 && !slices.Contains(candidates, configured) {
		candidates = append(candidates, configured)
		slices.Sort(candidates)
	}
	for _, tp := range candidates {
		cache := kv / float64(tp)
		if heads > 0 {
			cache = kv * float64(max(1, heads/tp)) / float64(heads)
		}
		if float64(weights)/(1024*1024*float64(tp))+cache <= available*.9 {
			return tp
		}
	}
	return nil
}

func (e *laneEngine) compatibilityPrecheck(ctx context.Context, name string, plan map[string]any) map[string]any {
	args, _ := textList(plan["extra_args"])
	m := e.hfMetadata.get(ctx, name, planRevision(args))
	arches, _ := textList(m["architectures"])
	out := map[string]any{"model": name, "hf_source": m["source"], "model_kind": classifyModel(stringField(m, "pipeline_tag"), arches, stringField(m, "model_type"))}
	for _, k := range []string{"weight_bytes", "host_resident_bytes", "kv_per_token_bytes", "max_context_length", "quantization_method", "per_gpu_total_mb", "per_gpu_free_mb", "hardware_max_tp", "fit_tp_idle", "fit_tp_current", "unsupported_reason"} {
		out[k] = m[k]
	}
	if src := stringField(m, "source"); src == "error:model-not-found-or-unauthorized" || src == "error:model-gated" {
		out["unsupported_reason"] = strings.TrimPrefix(src, "error:")
		return out
	}
	diskBytes, _ := nodeInt(m["weight_bytes"])
	hostBytes, _ := nodeInt(m["host_resident_bytes"])
	weights := max(0, diskBytes-hostBytes)
	if diskBytes > 0 {
		out["weight_bytes"] = weights
	}
	if weights == 0 {
		weights = diskBytes
	}
	if diskBytes <= 0 {
		return out
	}
	e.gpu.Poll(ctx)
	snap := e.gpu.Snapshot()
	chosen := calibrationSlice(plan, snap.Devices)
	if pin := strings.TrimSpace(stringField(plan, "gpu_devices")); (pin == "" || pin == "all") && len(chosen) > 0 {
		chosen = chosen[:1<<(bits.Len(uint(len(chosen)))-1)]
	}
	if len(chosen) == 0 {
		return out
	}
	total, free := chosen[0].Total, chosen[0].Free
	for _, d := range chosen {
		total = min(total, d.Total)
		free = min(free, d.Free)
	}
	hardware := 1 << (bits.Len(uint(len(chosen))) - 1)
	configured, _ := nodeInt(plan["tensor_parallel_size"])
	if configured > len(chosen) {
		configured = 0
	}
	kv, _ := nodeInt(m["kv_per_token_bytes"])
	heads, _ := nodeInt(m["num_key_value_heads"])
	layers, _ := nodeInt(m["num_hidden_layers"])
	dim, _ := finiteNumber(m["kv_head_dim"])
	if layers > 0 && heads > 0 && dim > 0 {
		dtype := strings.ToLower(stringField(plan, "kv_cache_dtype"))
		if dtype == "" || dtype == "auto" {
			dtype = strings.ToLower(stringField(plan, "dtype"))
		}
		if dtype != "" && dtype != "auto" {
			kv = int(2 * float64(layers) * float64(heads) * dim * float64(dtypeBytes(dtype)))
		}
	}
	floor := float64(kv) * 2048 / (1024 * 1024)
	out["per_gpu_total_mb"] = total
	out["per_gpu_free_mb"] = free
	out["hardware_max_tp"] = hardware
	out["fit_tp_idle"] = feasibleTP(weights, total, hardware, configured, floor, heads)
	out["fit_tp_current"] = feasibleTP(weights, free, hardware, configured, floor, heads)
	if out["fit_tp_idle"] == nil {
		if feasibleTP(weights, total, hardware, configured, 0, heads) == nil {
			out["unsupported_reason"] = "insufficient-vram-for-weights"
		} else {
			out["unsupported_reason"] = "insufficient-vram-for-min-kv-cache"
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.overlayLocked(name)
	p := e.profiles[name]
	p["host_resident_bytes"] = m["host_resident_bytes"]
	ov := effectiveOverrides(&e.cfg, name)
	if _, set := ov["disk_size_bytes"]; !set {
		p["disk_size_bytes"] = diskBytes
	}
	if _, set := ov["base_residency_mb"]; !set && (p["residency_source"] == nil || p["residency_source"] == "hf") {
		p["base_residency_mb"] = float64(weights) / (1024 * 1024)
		p["residency_source"] = "hf"
	}
	if _, set := ov["kv_per_token_bytes"]; !set && kv > 0 {
		p["kv_per_token_bytes"] = kv
	}
	if _, set := ov["max_context_length"]; !set && m["max_context_length"] != nil {
		p["max_context_length"] = m["max_context_length"]
	}
	if heads > 0 {
		p["num_key_value_heads"] = heads
	}
	if reason := out["unsupported_reason"]; reason != nil {
		p["calibration_unsupported"] = true
		p["calibration_unsupported_reason"] = reason
	}
	e.changedLocked()
	return out
}
