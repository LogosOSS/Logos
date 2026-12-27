package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"logos.local/worker/device"
	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

type modelKey struct {
	Key               map[string]any
	Hash, Fingerprint string
	GPUCount          int
}
type centralState struct {
	keys   map[string]modelKey
	stored map[string]map[string]any
}

// Key digests are also computed by deployed workers. Match their sorted,
// compact JSON, including ASCII escapes and floating-point type distinctions.
func canonicalJSON(value any) string {
	var buf strings.Builder
	var write func(any)
	write = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			buf.WriteByte('{')
			for i, k := range slices.Sorted(maps.Keys(x)) {
				if i > 0 {
					buf.WriteByte(',')
				}
				write(k)
				buf.WriteByte(':')
				write(x[k])
			}
			buf.WriteByte('}')
		case []any:
			buf.WriteByte('[')
			for i, a := range x {
				if i > 0 {
					buf.WriteByte(',')
				}
				write(a)
			}
			buf.WriteByte(']')
		case []string:
			buf.WriteByte('[')
			for i, a := range x {
				if i > 0 {
					buf.WriteByte(',')
				}
				write(a)
			}
			buf.WriteByte(']')
		case json.Number:
			if strings.ContainsAny(x.String(), ".eE") {
				f, err := x.Float64()
				if err == nil {
					write(f)
					return
				}
			}
			buf.WriteString(x.String())
		case float64:
			f := strconv.FormatFloat(x, 'g', -1, 64)
			abs := math.Abs(x)
			if abs == 0 || abs >= 1e-4 && abs < 1e16 {
				f = strconv.FormatFloat(x, 'f', -1, 64)
				if !strings.Contains(f, ".") {
					f += ".0"
				}
			}
			buf.WriteString(f)
		case string:
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			_ = enc.Encode(x)
			for _, r := range strings.TrimSuffix(b.String(), "\n") {
				if r < 127 {
					buf.WriteRune(r)
				} else if r <= 0xffff {
					fmt.Fprintf(&buf, "\\u%04x", r)
				} else {
					a, b := utf16.EncodeRune(r)
					fmt.Fprintf(&buf, "\\u%04x\\u%04x", a, b)
				}
			}
		default:
			b, _ := json.Marshal(v)
			buf.Write(b)
		}
	}
	write(value)
	return buf.String()
}

func digest(value any) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(canonicalJSON(value)))) }

func modelPlan(entry settings.ModelEntry, global []string) map[string]any {
	plan := map[string]any{"model": entry.Name}
	for k, v := range entry.Capability {
		if k != "nightly_prefix_caching" && k != "nightly_ngram" {
			plan[k] = v
		}
	}
	for k, v := range entry.Overrides {
		if _, present := plan[k]; !present && k != "model" && !strings.HasPrefix(k, "_") {
			plan[k] = v
		}
	}
	// A Rust serving lane and its measurement must use the same per-model
	// environment even when an older capability also defines env_overrides.
	if env := entry.Overrides["env_overrides"]; env != nil && (lane.ModelRustText(entry.Overrides) || lane.ModelRustText(entry.Capability)) {
		plan["env_overrides"] = env
	}
	if len(global) > 0 {
		args, _ := textList(plan["extra_args"])
		plan["extra_args"] = append(slices.Clone(global), args...)
	}
	return plan
}

func calibrationSlice(plan map[string]any, devices []device.Info) []device.Info {
	pin := strings.TrimSpace(stringField(plan, "gpu_devices"))
	if !gpuPool.MatchString(pin) || pin == "all" || pin == "none" {
		return devices
	}
	out := []device.Info{}
	for ix := range strings.SplitSeq(pin, ",") {
		n, _ := strconv.Atoi(ix)
		for _, d := range devices {
			if d.Extra.Index == n {
				out = append(out, d)
				break
			}
		}
	}
	return out
}

func calibrationKey(cfg *settings.Config, entry settings.ModelEntry, hw device.Summary, version string) modelKey {
	plan := modelPlan(entry, cfg.Engines.VLLM.Args)
	relevant := map[string]any{}
	for k, v := range plan {
		if k != "model" && k != "gpu_devices" && !strings.HasPrefix(k, "_") {
			relevant[k] = v
		}
	}
	fingerprint := digest(relevant)
	for _, k := range []string{"tensor_parallel_size", "max_model_len", "kv_cache_memory_bytes"} {
		delete(relevant, k)
	}
	chosen := calibrationSlice(plan, hw.Devices)
	type gpuClass struct {
		Name    string
		Memory  int
		Compute *string
	}
	byKey := map[string]gpuClass{}
	for _, d := range chosen {
		class := gpuClass{d.Name, int(math.RoundToEven(d.Total/256)) * 256, d.Extra.ComputeCapability}
		byKey[canonicalJSON([]any{class.Name, class.Memory, class.Compute})] = class
	}
	classes := []any{}
	for _, id := range slices.Sorted(maps.Keys(byKey)) {
		c := byKey[id]
		var cap any
		if c.Compute != nil {
			cap = *c.Compute
		}
		classes = append(classes, map[string]any{"name": c.Name, "memory_mb": c.Memory, "compute_capability": cap})
	}
	sleep := true
	for _, m := range []map[string]any{cfg.Logos.Overrides[entry.Name], cfg.Engines.VLLM.Overrides[entry.Name]} {
		if flag, ok := m["enable_sleep_mode"].(bool); ok {
			sleep = flag
		}
	}
	key := map[string]any{"schema": 2, "backend": "cuda", "gpus": classes, "vllm_version": version, "nccl_p2p_available": cfg.Engines.VLLM.NCCLP2P, "sleep_enabled": sleep && !cfg.Engines.VLLM.DisableSleep, "plan_hash": digest(relevant)}
	args, _ := textList(plan["extra_args"])
	if attention := lane.AttentionBackend(stringField(plan, "attention_backend"), args, hw.CUDAArch()); attention != "" {
		key["attention_backend"] = attention
	}
	if prefix, ok := plan["enable_prefix_caching"].(bool); ok && !prefix {
		key["enable_prefix_caching_cli"] = 2
	}
	return modelKey{key, digest(key), fingerprint, len(chosen)}
}

func selectionCovered(p, plan map[string]any) bool {
	measured := p
	if tp, ok := nodeInt(plan["tensor_parallel_size"]); ok && tp > 0 {
		runs, _ := p["calibrations_by_tp"].([]any)
		if len(runs) > 0 {
			measured = nil
			for _, run := range runs {
				r, _ := run.(map[string]any)
				if n, ok := nodeInt(r["tp"]); ok && n == tp {
					measured = r
					break
				}
			}
			if measured == nil {
				return false
			}
		} else if n, ok := nodeInt(p["tensor_parallel_size"]); ok && n > 0 && n != tp {
			return false
		}
	}
	kv, err := settings.MemoryMB(stringField(plan, "kv_cache_memory_bytes"))
	hasKV := err == nil
	low, lo := finiteNumber(measured["min_kv_cache_mb"])
	high, hi := finiteNumber(measured["max_kv_cache_mb"])
	if hasKV && lo && hi && (kv < low-1e-6 || kv > high+1e-6) {
		return false
	}
	if length, ok := nodeInt(plan["max_model_len"]); ok && length > 0 {
		pairs, _ := measured["kv_cache_to_max_model_len_pairs"].([]any)
		best := 0
		for _, pair := range pairs {
			r, _ := pair.(map[string]any)
			sample, _ := finiteNumber(r["kv_mb"])
			limit, _ := nodeInt(r["max_model_len"])
			if !hasKV || sample <= kv+1e-6 {
				best = max(best, limit)
			}
		}
		if best > 0 && length > best {
			return false
		}
	}
	return true
}

func (e *laneEngine) refreshKeysLocked() {
	keys := map[string]modelKey{}
	hw := e.gpu.Snapshot()
	for _, entry := range e.cfg.Entries {
		k := calibrationKey(&e.cfg, entry, hw, e.version)
		name := entry.Name
		keys[name] = k
		record := e.profiles[name]
		if record == nil {
			continue
		}
		prior, exists := e.central.keys[name]
		differentKey := exists && prior.Hash != k.Hash
		if record["calibration_id"] != nil && (differentKey || record["config_fingerprint"] != k.Fingerprint && !selectionCovered(record, modelPlan(entry, e.cfg.Engines.VLLM.Args))) {
			record["calibration_stale"] = true
		}
	}
	e.central.keys = keys
}

func (e *laneEngine) keyFieldsLocked() map[string]any {
	hashes := map[string]string{}
	counts := map[string]int{}
	fingerprints := map[string]string{}
	for name, k := range e.central.keys {
		hashes[name] = k.Hash
		counts[name] = k.GPUCount
		fingerprints[name] = k.Fingerprint
	}
	out := map[string]any{"calibration_key_hashes": hashes, "slice_gpu_counts": counts}
	if len(fingerprints) > 0 {
		out["config_fingerprints"] = fingerprints
	}
	return out
}
