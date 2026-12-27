package nightly

import (
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

type runSettings struct {
	Dataset     string  `json:"dataset"`
	Subset      string  `json:"subset"`
	Split       string  `json:"split"`
	TextColumn  string  `json:"text_column"`
	Profile     string  `json:"profile"`
	Concurrency int     `json:"concurrency"`
	Seed        int     `json:"seed"`
	Overrides   data    `json:"serving_overrides"`
	Workload    *string `json:"workload_id"`
	Samples     int     `json:"samples"`
	MaxOutput   int     `json:"max_output_tokens"`
}
type runBatch struct {
	Configurations []runSettings `json:"configurations"`
	Repetitions    int           `json:"repetitions"`
}
type runRequest struct {
	runSettings
	Pair    int64       `json:"model_provider_id"`
	Batch   *runBatch   `json:"batch"`
	recheck *p95Capture // Internal only. Manual jobs always publish their own measurements.
}

var splitPattern = regexp.MustCompile(`^[\pL\pN_.-]+$`)
var quantPattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]*$`)
var cachePattern = regexp.MustCompile(`^(?:[0-9]+(?:[.][0-9]+)?[KMGkmg]?)?$`)

func initialRun() runSettings {
	return runSettings{Dataset: "openai/gsm8k", Subset: "main", Split: "test", TextColumn: "question", Profile: "synchronous", Concurrency: 1, Seed: 42, Overrides: data{}, Samples: 5, MaxOutput: 512}
}
func parseRun(raw data, strict bool) (runSettings, error) {
	s := initialRun()
	bytes, e := json.Marshal(raw)
	if e != nil {
		return s, e
	}
	d := json.NewDecoder(strings.NewReader(string(bytes)))
	d.UseNumber()
	if strict {
		d.DisallowUnknownFields()
	}
	if d.Decode(&s) != nil || !datasetID.MatchString(s.Dataset) || utf8.RuneCountInString(s.Dataset) > 200 || s.Subset == "" || utf8.RuneCountInString(s.Subset) > 200 || !splitPattern.MatchString(s.Split) || utf8.RuneCountInString(s.Split) > 100 || s.TextColumn == "" || utf8.RuneCountInString(s.TextColumn) > 200 || !slices.Contains([]string{"synchronous", "concurrent"}, s.Profile) || s.Concurrency < 1 || s.Concurrency > 32 || s.Seed < 0 || s.Seed > 2147483647 || s.MaxOutput < 1 || s.MaxOutput > 4096 || s.Samples < 1 || s.Samples > 500 || s.Workload == nil && s.Samples > 100 || s.Workload != nil && !checksum(*s.Workload) || s.Overrides == nil {
		return s, bad("Invalid benchmark run settings")
	}
	maps.DeleteFunc(s.Overrides, func(_ string, v any) bool { return v == nil })
	for key, v := range s.Overrides {
		if !validOverride(key, v) {
			return s, bad("Invalid serving override: " + key)
		}
	}
	return s, nil
}

func validOverride(key string, v any) bool {
	in := func(choices string) bool {
		s, ok := v.(string)
		return ok && slices.Contains(strings.Fields(choices), s)
	}
	inRange := func(lo, hi int64) bool { n, ok := whole(v); return ok && n >= lo && n <= hi }
	switch key {
	case "tensor_parallel_size", "pipeline_parallel_size":
		return inRange(1, 64)
	case "max_num_seqs":
		return inRange(0, 65536)
	case "max_num_batched_tokens":
		return inRange(1, 1<<63-1)
	case "max_model_len":
		return inRange(0, 1<<63-1)
	case "gpu_memory_utilization":
		f, ok := number(v)
		return ok && f >= 0.1 && f <= 1
	case "enforce_eager", "disable_custom_all_reduce", "enable_prefix_caching":
		_, ok := v.(bool)
		return ok
	case "attention_backend":
		return in("FLASHINFER FLASH_ATTN TRITON_ATTN FLEX_ATTENTION TURBOQUANT")
	case "kv_cache_dtype":
		return in("auto fp8 fp8_e4m3 fp8_e5m2 turboquant_k8v4 turboquant_4bit_nc turboquant_k3v4_nc turboquant_3bit_nc")
	case "dtype":
		return in("auto float16 bfloat16 float32 half float")
	case "speculative_config":
		s, ok := v.(string)
		return ok && slices.Contains([]string{"", qwenMTP, ngram}, s)
	case "kv_cache_memory_bytes":
		s, ok := v.(string)
		return ok && len(s) <= 32 && cachePattern.MatchString(s)
	case "quantization":
		s, ok := v.(string)
		return ok && len(s) <= 64 && quantPattern.MatchString(s)
	case "hf_overrides":
		return obj(v) != nil
	default:
		return false
	}
}

func parseRunRequest(raw data) (runRequest, error) {
	pair, ok := whole(raw["model_provider_id"])
	if !ok || pair < 1 {
		return runRequest{}, bad("Invalid provider-model pair")
	}
	s, e := parseRun(raw, false)
	if e != nil {
		return runRequest{}, e
	}
	req := runRequest{runSettings: s, Pair: pair}
	if value := raw["batch"]; value != nil {
		b := obj(value)
		configs := arr(b["configurations"])
		if b == nil || len(configs) == 0 || len(configs) > 1000 || slices.ContainsFunc(slices.Collect(maps.Keys(b)), func(k string) bool { return k != "configurations" && k != "repetitions" }) {
			return req, bad("Invalid benchmark batch")
		}
		reps := int64(1)
		if x, exists := b["repetitions"]; exists {
			reps, ok = whole(x)
		}
		if !ok || reps < 1 || reps > 10000 || int64(len(configs))*reps > 10000 {
			return req, bad("A batch supports at most 10,000 runs.")
		}
		batch := &runBatch{Repetitions: int(reps)}
		for _, c := range configs {
			if obj(c) == nil {
				return req, bad("Invalid benchmark configuration")
			}
			config, e := parseRun(obj(c), true)
			if e != nil {
				return req, e
			}
			if len(batch.Configurations) > 0 {
				first := batch.Configurations[0].Overrides
				if len(config.Overrides) != len(first) || slices.ContainsFunc(slices.Collect(maps.Keys(first)), func(k string) bool { _, found := config.Overrides[k]; return !found }) {
					return req, bad("Specify the same serving override keys in every batch configuration.")
				}
			}
			batch.Configurations = append(batch.Configurations, config)
		}
		req.Batch = batch
	}
	return req, nil
}

func (r runRequest) configs() ([]runSettings, int) {
	if r.Batch == nil {
		return []runSettings{r.runSettings}, 1
	}
	return r.Batch.Configurations, r.Batch.Repetitions
}

func (r runRequest) manualAllowed() error {
	configs, _ := r.configs()
	for _, s := range configs {
		if _, set := s.Overrides["speculative_config"]; set {
			return errors.New("Speculative decoding overrides are available to Nightly only.")
		}
	}
	return nil
}
