package worker

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
)

var cacheSizeRE = regexp.MustCompile(`^([0-9]+)(?:\.([0-9]+))?([kKmMgGtT]?)$`)

func insightCache(value any) any {
	switch v := value.(type) {
	case int:
		if v > 0 {
			return v
		}
	case int64:
		if v > 0 {
			return v
		}
	case float64:
		if n := int64(v); float64(n) == v && n > 0 {
			return n
		}
	case json.Number:
		n, e := v.Int64()
		if e == nil && n > 0 {
			return n
		}
	case string:
		if len(v) > 32 {
			return nil
		}
		m := cacheSizeRE.FindStringSubmatch(strings.TrimSpace(v))
		if m == nil {
			return nil
		}
		suffix := m[3]
		exp := strings.Index("kmgt", strings.ToLower(suffix)) + 1
		if suffix == "" {
			exp = 0
		}
		base := int64(1000)
		if suffix == "" || suffix == strings.ToUpper(suffix) {
			if m[2] != "" {
				return nil
			}
			base = 1024
		}
		scalar := new(big.Int).Exp(big.NewInt(base), big.NewInt(int64(exp)), nil)
		n, _ := new(big.Int).SetString(m[1]+m[2], 10)
		n.Mul(n, scalar)
		n.Quo(n, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(len(m[2]))), nil))
		if n.Sign() > 0 {
			return json.Number(n.String())
		}
	}
	return nil
}
func publicSpec(raw string) string {
	if raw == "" {
		return ""
	}
	var spec map[string]any
	if json.Unmarshal([]byte(raw), &spec) != nil || spec == nil {
		return "custom"
	}
	if spec["method"] == "qwen3_5_mtp" {
		spec["method"] = "mtp"
	}
	if spec["num_speculative_tokens"] == float64(3) {
		if len(spec) == 2 && spec["method"] == "mtp" {
			return `{"method":"mtp","num_speculative_tokens":3}`
		}
		if len(spec) == 4 && spec["method"] == "ngram" && spec["prompt_lookup_min"] == float64(2) && spec["prompt_lookup_max"] == float64(5) {
			return `{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}`
		}
	}
	return "custom"
}

// RedactServing removes credentials from published benchmark settings and reports.
func RedactServing(v any) any {
	switch v := v.(type) {
	case map[string]any:
		result := make(map[string]any, len(v))
		for k, x := range v {
			n := strings.ToLower(k)
			if slices.Contains([]string{"api_key", "apikey", "authorization", "password", "secret", "token"}, n) || slices.ContainsFunc([]string{"-api-key", "_api_key", "-authorization", "_authorization", "-secret", "_secret", "-token", "_token"}, func(s string) bool { return strings.HasSuffix(n, s) }) {
				continue
			}
			result[k] = RedactServing(x)
		}
		return result
	case []any:
		out := make([]any, len(v))
		for i, x := range v {
			out[i] = RedactServing(x)
		}
		return out
	}
	return v
}

// PublicServingSettings extracts the observed launch settings for benchmark
// comparison. Worker command-line and model override precedence are preserved.
func PublicServingSettings(lane map[string]any) map[string]any {
	config, _ := lane["lane_config"].(map[string]any)
	vllm, _ := config["vllm_config"].(map[string]any)
	out := map[string]any{}
	for _, keys := range [][]string{placementKeys, servingKeys} {
		for _, k := range keys {
			if x, ok := vllm[k]; ok {
				out[k] = x
			}
		}
	}
	args, _ := vllm["extra_args"].([]any)
	for i, a := range args {
		flag, v, inline := strings.Cut(fmt.Sprint(a), "=")
		var key string
		switch flag {
		case "--pipeline-parallel-size", "-pp":
			key = "pipeline_parallel_size"
		case "--max-num-batched-tokens":
			key = "max_num_batched_tokens"
		case "--hf-overrides":
			key = "hf_overrides"
		default:
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				continue
			}
			v = fmt.Sprint(args[i+1])
		}
		var value any
		if json.Unmarshal([]byte(v), &value) != nil {
			value = v
		}
		out[key] = value
	}
	if str, ok := vllm["speculative_config"].(string); ok {
		out["speculative_config"] = publicSpec(str)
	}
	if blocked, ok := lane["nightly_blocked_vllm_fields"].([]any); ok {
		for _, k := range blocked {
			delete(out, fmt.Sprint(k))
		}
	}
	if launch, ok := lane["launch_settings"].(map[string]any); ok {
		delete(out, "kv_cache_dtype")
		delete(out, "speculative_config")
		dtype, _ := launch["kv_cache_dtype"].(string)
		if slices.Contains(strings.Fields("auto float16 bfloat16 float32 fp8 fp8_e4m3 fp8_e5m2 fp8_inc fp8_ds_mla fp8_e4m3fn fp8_e4m3fnuz nvfp4 turboquant_k8v4 turboquant_4bit_nc turboquant_k3v4_nc turboquant_3bit_nc"), dtype) {
			out["kv_cache_dtype"] = dtype
		}
		if str, ok := launch["speculative_config"].(string); ok {
			out["speculative_config"] = publicSpec(str)
		}
	}
	if bm, ok := lane["backend_metrics"].(map[string]any); ok {
		if n, ok := bm["pipeline_parallel_size"].(json.Number); ok {
			if v, err := n.Int64(); err == nil && v > 0 {
				out["pipeline_parallel_size"] = v
			}
		} else if v, ok := bm["pipeline_parallel_size"].(float64); ok && v > 0 && v == float64(int(v)) {
			out["pipeline_parallel_size"] = v
		}
	}
	if kv, ok := out["kv_cache_memory_bytes"]; ok {
		out["kv_cache_memory"] = kv
		delete(out, "kv_cache_memory_bytes")
	}
	if gpu := config["gpu_devices"]; gpu != nil && gpu != "" {
		out["gpu_devices"] = gpu
	}
	if cmd := lane["command"]; cmd != nil && cmd != "" {
		out["command"] = cmd
	}
	return RedactServing(out).(map[string]any)
}
