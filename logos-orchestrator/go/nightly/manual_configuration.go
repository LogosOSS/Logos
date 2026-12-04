package nightly

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const qwenMTPModel = "Qwen/Qwen3.8-27B"
const qwenMTP = `{"method":"mtp","num_speculative_tokens":3}`
const ngram = `{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}`

func arr(v any) []any { a, _ := v.([]any); return a }
func numeric(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	case json.Number:
		f, _ := n.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(n, 64)
		return f
	}
	return 0
}
func stringValues(v any) []string {
	var out []string
	for _, x := range arr(v) {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func servingLane(runtime data, model, laneID string) (data, error) {
	var first data
	for _, raw := range arr(runtime["lanes"]) {
		lane := obj(raw)
		if lane["model"] != model {
			continue
		}
		if laneID != "" {
			if lane["lane_id"] == laneID {
				return lane, nil
			}
			continue
		}
		if first == nil {
			first = lane
		}
		if (lane["runtime_state"] == "loaded" || lane["runtime_state"] == "running") && lane["sleep_state"] != "sleeping" {
			return lane, nil
		}
	}
	if laneID != "" {
		return nil, fmt.Errorf("Nightly benchmark lane '%s' for '%s' is missing from worker status", laneID, model)
	}
	return first, nil
}

func validateWorkerOverrides(overrides, limits data, nightly bool) error {
	current := obj(limits["current"])
	choices := obj(limits["nightly_vllm_choices"])
	for _, entry := range []struct {
		key, label string
		restricted bool
	}{{"speculative_config", "speculative decoding mode", true}, {"enable_prefix_caching", "prefix caching mode", nightly}, {"kv_cache_dtype", "KV cache dtype", nightly}} {
		value, ok := overrides[entry.key]
		if !entry.restricted || !ok {
			continue
		}
		d, e := json.Marshal(choices[entry.key])
		var candidates []any
		if e == nil {
			_ = json.Unmarshal(d, &candidates)
		}
		if !slices.Contains(candidates, value) {
			return fmt.Errorf("This worker or lane does not support the requested Nightly %s.", entry.label)
		}
	}
	effective := data{}
	maps.Copy(effective, current)
	maps.Copy(effective, overrides)
	restriction := str(obj(limits["attention_backend_restrictions"])[str(effective["attention_backend"])])
	if len(overrides) == 0 {
		if restriction != "" {
			return errors.New(restriction)
		}
		return nil
	}
	if seq, tok := numeric(effective["max_num_seqs"]), numeric(effective["max_num_batched_tokens"]); seq > 0 && tok > 0 && tok < seq {
		return errors.New("Max batched tokens must be at least max sequences.")
	}
	if limits["metal_batching"] == true {
		for k := range overrides {
			if k != "max_num_seqs" && k != "max_num_batched_tokens" {
				return errors.New("Metal workers support batching overrides only.")
			}
		}
		return nil
	}
	if limits["gpu_count"] == nil {
		return errors.New("Worker GPU information is unavailable. Wait for its next status report before changing vLLM settings.")
	}
	count := int(numeric(limits["gpu_count"]))
	if count == 0 {
		return errors.New("This worker has no available NVIDIA GPUs for this model.")
	}
	tp, pp := max(1, int(numeric(effective["tensor_parallel_size"]))), max(1, int(numeric(effective["pipeline_parallel_size"])))
	if overrides["speculative_config"] == ngram && pp != 1 {
		return errors.New("Nightly N-gram decoding requires pipeline parallel size 1.")
	}
	if restriction != "" {
		return errors.New(restriction)
	}
	backend := str(effective["attention_backend"])
	turbo := strings.HasPrefix(str(effective["kv_cache_dtype"]), "turboquant_")
	if backend == "TURBOQUANT" && !turbo {
		return errors.New("TURBOQUANT requires a turboquant KV cache dtype. Select a compatible KV cache dtype first.")
	}
	if backend != "" && backend != "TURBOQUANT" && turbo {
		return errors.New("TurboQuant KV cache requires the TURBOQUANT attention backend; choose another KV cache dtype.")
	}
	if tp*pp > count {
		return fmt.Errorf("Tensor parallel size (%d) × pipeline parallel size (%d) requires %d GPUs, but this worker has only %d available for this model.", tp, pp, tp*pp, count)
	}
	if raw := strings.ToUpper(str(overrides["kv_cache_memory_bytes"])); raw != "" {
		units := map[byte]float64{'K': 1 << 10, 'M': 1 << 20, 'G': 1 << 30}
		factor := units[raw[len(raw)-1]]
		if factor == 0 {
			factor = 1
		} else {
			raw = raw[:len(raw)-1]
		}
		n := numeric(raw) * factor
		if n <= 0 {
			return errors.New("KV cache memory must be greater than zero, or empty to keep the current setting.")
		}
		if maxBytes := numeric(limits["gpu_memory_bytes"]); maxBytes > 0 && n >= maxBytes {
			return fmt.Errorf("KV cache memory per GPU must be smaller than its total memory (%g GiB); model weights also need GPU memory.", maxBytes/(1<<30))
		}
	}
	return nil
}
