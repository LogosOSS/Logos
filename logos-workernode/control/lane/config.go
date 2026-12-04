package lane

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

type Config struct {
	ID       *string `json:"lane_id"`
	Model    string  `json:"model"`
	VLLM     bool    `json:"vllm"`
	Parallel int     `json:"num_parallel"`
	Context  int     `json:"context_length"`
	Flash    bool    `json:"flash_attention"`
	GPUs     string  `json:"gpu_devices"`
	Engine   Options `json:"vllm_config"`
	AutoTP   bool    `json:"auto_tensor_parallel"`
}
type Options struct {
	Binary          string            `json:"vllm_binary"`
	TP              int               `json:"tensor_parallel_size"`
	MaxLen          int               `json:"max_model_len"`
	MaxSeqs         int               `json:"max_num_seqs"`
	Dtype           string            `json:"dtype"`
	Quant           string            `json:"quantization"`
	Shard           *bool             `json:"sharded_checkpoint_enabled"`
	GMU             *float64          `json:"gpu_memory_utilization"`
	KV              string            `json:"kv_cache_memory_bytes"`
	KVType          string            `json:"kv_cache_dtype"`
	Eager           bool              `json:"enforce_eager"`
	Attention       string            `json:"attention_backend"`
	Prefix          bool              `json:"enable_prefix_caching"`
	TokenDetails    bool              `json:"enable_prompt_tokens_details"`
	NoReduce        bool              `json:"disable_custom_all_reduce"`
	Sleep           bool              `json:"enable_sleep_mode"`
	DevMode         bool              `json:"server_dev_mode"`
	AutoTools       bool              `json:"enable_auto_tool_choice"`
	ToolParser      string            `json:"tool_call_parser"`
	ReasoningParser string            `json:"reasoning_parser"`
	GraphSizes      string            `json:"cuda_graph_sizes"`
	Offload         float64           `json:"cpu_offload_gb"`
	MMCache         float64           `json:"mm_processor_cache_gb"`
	Template        string            `json:"chat_template"`
	TemplateArgs    map[string]any    `json:"chat_template_kwargs"`
	Speculative     string            `json:"speculative_config"`
	Args            []string          `json:"extra_args"`
	Env             map[string]string `json:"env_overrides"`
}

var gpuPattern = regexp.MustCompile(`^[0-9]+(,[0-9]+)*$`)
var kvPattern = regexp.MustCompile(`^[0-9]+([.][0-9]+)?[GMK]?$`)

func defaults() Config {
	return Config{VLLM: true, Parallel: 20, Context: 4096, Flash: true, AutoTP: true, Engine: Options{Binary: "vllm", TP: 1, Dtype: "auto", Prefix: true, TokenDetails: true, AutoTools: true, MMCache: 4, TemplateArgs: map[string]any{}, Args: []string{}, Env: map[string]string{}}}
}

// Scalars in configs written by earlier Core versions may use quoted forms.
func normalizeScalars(raw map[string]any, typ reflect.Type) map[string]any {
	out := maps.Clone(raw)
	for _, f := range reflect.VisibleFields(typ) {
		key := f.Tag.Get("json")
		v, ok := out[key]
		if !ok {
			continue
		}
		fieldType := f.Type
		if fieldType.Kind() == reflect.Pointer {
			fieldType = fieldType.Elem()
		}
		if inner, ok := v.(map[string]any); ok && fieldType.Kind() == reflect.Struct {
			out[key] = normalizeScalars(inner, fieldType)
			continue
		}
		s, ok := v.(string)
		if !ok {
			continue
		}
		s = strings.TrimSpace(s)
		switch fieldType.Kind() {
		case reflect.Bool:
			switch strings.ToLower(s) {
			case "1", "true", "t", "yes", "y", "on":
				out[key] = true
			case "0", "false", "f", "no", "n", "off":
				out[key] = false
			}
		case reflect.Int:
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				out[key] = n
			} else if f, err := strconv.ParseFloat(s, 64); err == nil && f == math.Trunc(f) && f > math.MinInt64 && f < math.MaxInt64 {
				out[key] = int64(f)
			}
		case reflect.Float64:
			if n, err := strconv.ParseFloat(s, 64); err == nil {
				out[key] = n
			}
		}
	}
	return out
}

func Decode(raw map[string]any) (Config, error) {
	c := defaults()
	b, err := json.Marshal(normalizeScalars(raw, reflect.TypeFor[Config]()))
	if err != nil {
		return Config{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return Config{}, err
	}
	if strings.TrimSpace(c.Model) == "" || !c.VLLM || c.Parallel < 1 || c.Context < 128 {
		return Config{}, errors.New("lane requires a model, vLLM, positive parallelism and context of at least 128")
	}
	c.GPUs = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.GPUs), " ", ""))
	switch c.GPUs {
	case "", "all", "none":
	default:
		if !gpuPattern.MatchString(c.GPUs) {
			return Config{}, errors.New("invalid GPU selector")
		}
	}
	v := &c.Engine
	if v.TP < 1 || v.MaxLen < 0 || v.MaxSeqs < 0 || v.Offload < 0 || v.MMCache < 0 || v.GMU != nil && (*v.GMU < 0.1 || *v.GMU > 1) {
		return Config{}, errors.New("invalid vLLM memory or parallelism settings")
	}
	if v.GMU != nil && (math.IsInf(*v.GMU, 0) || math.IsNaN(*v.GMU)) {
		return Config{}, errors.New("invalid GPU memory fraction")
	}
	v.KV = strings.ToUpper(strings.TrimSpace(v.KV))
	if v.KV != "" && !kvPattern.MatchString(v.KV) {
		return Config{}, fmt.Errorf("invalid KV cache size %q", v.KV)
	}
	if gpuPattern.MatchString(c.GPUs) {
		count, err := c.GPUCount(nil)
		if err != nil {
			return Config{}, err
		}
		if count > len(strings.Split(c.GPUs, ",")) {
			return Config{}, errors.New("parallelism exceeds lane GPU selection")
		}
	}
	for _, part := range strings.Split(v.Template, "/") {
		if part == ".." {
			return Config{}, errors.New("chat_template may not traverse parent directories")
		}
	}
	return c, nil
}

func (c Config) LaneID() string {
	id := c.Model
	if c.ID != nil && *c.ID != "" {
		id = *c.ID
	}
	return strings.NewReplacer("/", "_", ":", "_").Replace(id)
}
func (c Config) GPUCount(global []string) (int, error) {
	args := append([]string{"--tensor-parallel-size", strconv.Itoa(c.Engine.TP)}, global...)
	args = append(args, c.Engine.Args...)
	keys := map[string]int{"--tensor-parallel-size": 0, "-tp": 0, "--pipeline-parallel-size": 1, "-pp": 1, "--data-parallel-size": 2, "-dp": 2}
	sizes := [3]int{1, 1, 1}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		axis, ok := keys[flag]
		if !ok {
			continue
		}
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid %s", flag)
		}
		sizes[axis] = n
	}
	n := 1
	for _, size := range sizes {
		if size > math.MaxInt/n {
			return 0, errors.New("GPU parallelism exceeds host limits")
		}
		n *= size
	}
	return n, nil
}

// WithOverrides applies the worker's per-model settings to the effective launch.
func (c Config) WithOverrides(capability, explicit map[string]any, disableSleep bool) (Config, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return Config{}, err
	}
	var row map[string]any
	if err := json.Unmarshal(raw, &row); err != nil {
		return Config{}, err
	}
	vc := row["vllm_config"].(map[string]any)
	for k := range vc {
		if v, ok := capability[k]; ok && v != nil {
			vc[k] = v
		}
	}
	maps.Copy(vc, explicit)
	if disableSleep {
		vc["enable_sleep_mode"] = false
	}
	return Decode(row)
}
