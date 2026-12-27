package main

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"logos.local/worker/settings"
)

var cacheTypes = []string{"auto", "float16", "bfloat16", "float32", "fp8", "fp8_e4m3", "fp8_e5m2", "fp8_inc", "fp8_ds_mla", "fp8_e4m3fn", "fp8_e4m3fnuz", "nvfp4", "turboquant_k8v4", "turboquant_4bit_nc", "turboquant_k3v4_nc", "turboquant_3bit_nc"}

func speculation(value string) string {
	const mtp = `{"method":"mtp","num_speculative_tokens":3}`
	const ngram = `{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}`
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(value))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return "custom"
	}
	if obj["method"] == "qwen3_5_mtp" {
		obj["method"] = "mtp"
	}
	match := func(raw string) bool {
		var known map[string]any
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		_ = d.Decode(&known)
		return canonicalJSON(obj) == canonicalJSON(known)
	}
	if match(mtp) {
		return mtp
	}
	if match(ngram) {
		return ngram
	}
	return "custom"
}
func launchControls(args []string) (map[string]string, []string) {
	values := map[string]string{"kv_cache_dtype": "auto", "speculative_config": ""}
	blocked := map[string]bool{}
	for i, arg := range args {
		flag, v, inline := strings.Cut(arg, "=")
		flag = strings.ReplaceAll(flag, "_", "-")
		if !inline && i+1 < len(args) {
			v = args[i+1]
		}
		switch flag {
		case "--config", "-c", "--kv-transfer-config", "--attention-config", "-ac":
			values = nil
			for _, k := range []string{"kv_cache_dtype", "enable_prefix_caching", "speculative_config"} {
				blocked[k] = true
			}
		case "--attention-backend":
			for _, k := range []string{"kv_cache_dtype", "enable_prefix_caching", "speculative_config"} {
				blocked[k] = true
			}
		case "--kv-cache-dtype":
			blocked["kv_cache_dtype"] = true
			if values != nil && slices.Contains(cacheTypes, v) {
				values["kv_cache_dtype"] = v
			} else {
				delete(values, "kv_cache_dtype")
			}
		case "--kv-cache-dtype-skip-layers":
			blocked["kv_cache_dtype"] = true
			delete(values, "kv_cache_dtype")
		case "--speculative-config", "-sc":
			blocked["speculative_config"] = true
			if values != nil {
				values["speculative_config"] = speculation(v)
			}
		case "--enable-prefix-caching", "--no-enable-prefix-caching":
			blocked["enable_prefix_caching"] = true
		case "--spec-method", "--spec-model", "--spec-tokens":
			blocked["speculative_config"] = true
			delete(values, "speculative_config")
		default:
			if strings.HasPrefix(flag, "--speculative-config.") || strings.HasPrefix(flag, "-sc.") {
				blocked["speculative_config"] = true
				delete(values, "speculative_config")
			}
		}
	}
	if values == nil {
		values = map[string]string{}
	}
	keys := slices.Sorted(maps.Keys(blocked))
	if keys == nil {
		keys = []string{}
	}
	return values, keys
}
func engineSignature(v settings.VLLM) string {
	d := map[string]any{
		"allowed_media_domains":                       append([]string{}, v.Domains...),
		"metrics_path":                                v.MetricsPath,
		"metrics_timeout_seconds":                     v.MetricsTimeout,
		"flashinfer_loglevel":                         v.FlashinferLogLevel,
		"flashinfer_logdest":                          v.FlashinferLogDest,
		"nccl_p2p_available":                          v.NCCLP2P,
		"nccl_debug":                                  v.NCCLDebug,
		"nccl_debug_subsys":                           v.NCCLSubsystem,
		"disable_sleep_mode":                          v.DisableSleep,
		"global_extra_args":                           append([]string{}, v.Args...),
		"sharded_checkpoint_enabled":                  v.Shard,
		"sharded_checkpoint_convert_on_spawn":         v.ConvertOnSpawn,
		"sharded_checkpoint_min_tensor_parallel_size": v.ShardMinTP,
		"sharded_checkpoint_max_file_size_bytes":      v.ShardBytes,
	}
	return digest(d)
}
