// Package settings reads the worker's hardware configuration and credentials.
package settings

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	yaml "go.yaml.in/yaml/v3"
)

const DefaultModelStore = "/usr/share/logos/models"

type Worker struct {
	Port           int    `yaml:"port"`
	TLS            bool   `yaml:"tls_enabled"`
	Certificate    string `yaml:"tls_cert_path"`
	Key            string `yaml:"tls_key_path"`
	Poll           int    `yaml:"gpu_poll_interval"`
	PortStart      int    `yaml:"lane_port_start"`
	PortEnd        int    `yaml:"lane_port_end"`
	Name           string `yaml:"name"`
	MaxLanes       int    `yaml:"max_lanes"`
	Prefetch       bool   `yaml:"prefetch_missing_models"`
	Models         string `yaml:"models_path"`
	GPUs           string `yaml:"gpu_devices"`
	Cache          string `yaml:"cache_path"`
	AutoReboot     bool   `yaml:"auto_reboot_on_stuck_gpu"`
	RebootSentinel string `yaml:"reboot_sentinel_path"`
	Performance    int    `yaml:"gpu_performance_score"`
}
type Logos struct {
	Enabled      bool
	URL          string                    `yaml:"logos_url"`
	Key          string                    `yaml:"shared_key"`
	Insecure     bool                      `yaml:"allow_insecure_http"`
	Heartbeat    int                       `yaml:"heartbeat_interval_seconds"`
	Reconnect    int                       `yaml:"reconnect_backoff_seconds"`
	Refresh      int                       `yaml:"status_refresh_interval_seconds"`
	Metrics      int                       `yaml:"vllm_metrics_interval_seconds"`
	Inline       []any                     `yaml:"capabilities_models"`
	Capabilities []string                  `yaml:"-"`
	Configured   []string                  `yaml:"configured_models"`
	Overrides    map[string]map[string]any `yaml:"capabilities_overrides"`
}
type VLLM struct {
	Domains            []string                  `yaml:"allowed_media_domains"`
	MetricsPath        string                    `yaml:"metrics_path"`
	MetricsTimeout     int                       `yaml:"metrics_timeout_seconds"`
	FlashinferLogLevel int                       `yaml:"flashinfer_loglevel"`
	FlashinferLogDest  string                    `yaml:"flashinfer_logdest"`
	NCCLP2P            bool                      `yaml:"nccl_p2p_available"`
	NCCLDebug          string                    `yaml:"nccl_debug"`
	NCCLSubsystem      string                    `yaml:"nccl_debug_subsys"`
	Overrides          map[string]map[string]any `yaml:"model_overrides"`
	DisableSleep       bool                      `yaml:"disable_sleep_mode"`
	Args               []string                  `yaml:"global_extra_args"`
	Shard              bool                      `yaml:"sharded_checkpoint_enabled"`
	ConvertOnSpawn     bool                      `yaml:"sharded_checkpoint_convert_on_spawn"`
	ShardMinTP         int                       `yaml:"sharded_checkpoint_min_tensor_parallel_size"`
	ShardBytes         int64                     `yaml:"sharded_checkpoint_max_file_size_bytes"`
}
type ModelEntry struct {
	Name       string         `json:"model_name"`
	Capability map[string]any `json:"capability"`
	Overrides  map[string]any `json:"overrides"`
}
type Config struct {
	NodeSettings map[string]any `yaml:"-"`
	Worker       Worker
	Logos        Logos
	Engines      struct {
		VLLM  VLLM
		Metal map[string]any
	}
	Lanes       []map[string]any
	StaticLanes []map[string]any          `yaml:"static_lanes"`
	Profiles    map[string]map[string]any `yaml:"model_profile_overrides"`
	Entries     []ModelEntry              `yaml:"-"`
}

func Defaults() Config {
	c := Config{
		Worker:  Worker{Port: 80, Certificate: "certs/cert.pem", Key: "certs/key.pem", Poll: 5, PortStart: 11436, PortEnd: 11499, Name: "logos-workernode", Models: DefaultModelStore, GPUs: "all", Prefetch: true, AutoReboot: true, RebootSentinel: "/host/reboot-requested", Performance: 100},
		Logos:   Logos{Heartbeat: 5, Reconnect: 3, Refresh: 15, Metrics: 15, Overrides: map[string]map[string]any{}, Capabilities: []string{}, Configured: []string{}},
		Entries: []ModelEntry{}, NodeSettings: map[string]any{},
	}
	c.Engines.VLLM = VLLM{MetricsPath: "/metrics", MetricsTimeout: 5, Overrides: map[string]map[string]any{}, Shard: true, ConvertOnSpawn: true, ShardMinTP: 2, ShardBytes: 5 << 30}
	return c
}

func Load() (Config, error) {
	explicit := strings.TrimSpace(os.Getenv("LOGOS_WORKER_NODE_CONFIG"))
	paths := []string{"/app/config.yml", "config.yml"}
	if explicit != "" {
		paths = []string{explicit}
	}
	for _, p := range paths {
		file := filepath.Join(filepath.Dir(p), ".env")
		if data, err := os.ReadFile(file); err == nil {
			applyDotEnv(string(data))
			break
		}
	}
	var raw []byte
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err == nil {
			raw = data
			break
		}
		if !os.IsNotExist(err) {
			return Config{}, err
		}
	}
	c, err := Decode(raw)
	if err != nil {
		return Config{}, err
	}
	if v := strings.TrimSpace(os.Getenv("LOGOS_URL")); v != "" {
		c.Logos.URL = v
		c.Logos.Enabled = true
	}
	if v := strings.TrimSpace(os.Getenv("LOGOS_API_KEY")); v != "" {
		c.Logos.Key = v
	}
	if slices.Contains([]string{"1", "true", "yes"}, strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_ALLOW_INSECURE_HTTP")))) {
		c.Logos.Insecure = true
	}
	if raw := strings.TrimSpace(os.Getenv("MAX_LANES")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return Config{}, errors.New("MAX_LANES must be an integer")
		}
		c.Worker.MaxLanes = n
	}
	if c.Worker.Cache != "" && strings.TrimSpace(os.Getenv("LOGOS_WORKER_CACHE_ROOT")) == "" {
		path := c.Worker.Cache
		if path == "~" || strings.HasPrefix(path, "~/") {
			if home, err := os.UserHomeDir(); err == nil {
				path = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(path, "~"), "/"))
			}
		}
		if err := os.Setenv("LOGOS_WORKER_CACHE_ROOT", path); err != nil {
			return Config{}, err
		}
	}
	return c, nil
}

func applyDotEnv(raw string) {
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if !ok || key == "" {
			continue
		}
		if _, ok := os.LookupEnv(key); ok {
			continue
		}
		if len(value) >= 2 && value[0] == value[len(value)-1] && (value[0] == '\'' || value[0] == '"') {
			value = value[1 : len(value)-1]
		}
		_ = os.Setenv(key, value)
	}
}

var gpuList = regexp.MustCompile(`^[0-9]+(,[0-9]+)*$`)
var hostLabel = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func Decode(raw []byte) (Config, error) {
	c := Defaults()
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Config{}, err
	}
	if len(doc.Content) > 0 {
		if err := doc.Decode(&c); err != nil {
			return Config{}, err
		}
		var legacy struct {
			Worker  map[string]any
			Logos   map[string]any
			Engines struct {
				Ollama map[string]string
				VLLM   map[string]any
			}
		}
		if err := doc.Decode(&legacy); err != nil {
			return Config{}, err
		}
		for _, key := range []string{"gpu_devices", "auto_reboot_on_stuck_gpu", "prefetch_missing_models", "gpu_poll_interval", "gpu_performance_score"} {
			if v, ok := legacy.Worker[key]; ok {
				c.NodeSettings[key] = v
			}
		}
		for _, key := range []string{"disable_sleep_mode", "nccl_p2p_available", "nccl_debug", "nccl_debug_subsys", "flashinfer_loglevel", "allowed_media_domains", "sharded_checkpoint_enabled", "sharded_checkpoint_convert_on_spawn", "sharded_checkpoint_min_tensor_parallel_size", "sharded_checkpoint_max_file_size_bytes"} {
			if v, ok := legacy.Engines.VLLM[key]; ok {
				c.NodeSettings[key] = v
			}
		}
		for _, key := range []string{"heartbeat_interval_seconds", "reconnect_backoff_seconds", "status_refresh_interval_seconds", "vllm_metrics_interval_seconds"} {
			if v, ok := legacy.Logos[key]; ok {
				c.NodeSettings[key] = v
			}
		}
		if _, ok := legacy.Engines.VLLM["global_extra_args"].([]any); ok {
			c.NodeSettings["global_extra_args"] = slices.Clone(c.Engines.VLLM.Args)
		}
		for key, dst := range map[string]*string{"models_path": &c.Worker.Models, "gpu_devices": &c.Worker.GPUs} {
			if _, present := legacy.Worker[key]; !present {
				if value, present := legacy.Engines.Ollama[key]; present {
					*dst = value
				}
			}
		}
	}
	old := "/usr/share/ollama/.ollama/models"
	if c.Worker.Models == old || strings.HasPrefix(c.Worker.Models, old+"/") {
		c.Worker.Models = DefaultModelStore + strings.TrimPrefix(c.Worker.Models, old)
	}
	c.Worker.GPUs = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(c.Worker.GPUs), " ", ""))
	if !slices.Contains([]string{"", "all", "none"}, c.Worker.GPUs) && !gpuList.MatchString(c.Worker.GPUs) {
		return Config{}, errors.New("invalid worker.gpu_devices selector")
	}
	if c.Worker.Poll <= 0 || c.Worker.Performance < 1 || c.Worker.Port < 1 || c.Worker.Port > 65535 || c.Worker.PortStart < 1 || c.Worker.PortEnd > 65535 || c.Worker.PortEnd < c.Worker.PortStart {
		return Config{}, errors.New("invalid worker port range, GPU polling interval or performance score")
	}
	if min(c.Logos.Heartbeat, c.Logos.Reconnect, c.Logos.Refresh, c.Logos.Metrics) < 1 {
		return Config{}, errors.New("Logos intervals must be positive")
	}
	v := &c.Engines.VLLM
	if v.ShardMinTP < 2 || v.ShardBytes < 1 || v.MetricsTimeout < 1 || v.FlashinferLogLevel < 0 || v.FlashinferLogLevel > 10 {
		return Config{}, errors.New("invalid vLLM sharding, metrics or logging setting")
	}
	v.NCCLDebug = strings.ToUpper(strings.TrimSpace(v.NCCLDebug))
	v.NCCLSubsystem = strings.ToUpper(strings.TrimSpace(v.NCCLSubsystem))
	var domains []string
	for _, d := range v.Domains {
		if len(d) > 253 {
			return Config{}, errors.New("allowed_media_domains requires bare ASCII hostnames")
		}
		for label := range strings.SplitSeq(d, ".") {
			if !hostLabel.MatchString(label) {
				return Config{}, errors.New("allowed_media_domains requires bare ASCII hostnames")
			}
		}
		if name := strings.ToLower(d); !slices.Contains(domains, name) {
			domains = append(domains, name)
		}
	}
	v.Domains = domains
	if err := c.normalizeModels(); err != nil {
		return Config{}, err
	}
	return c, nil
}
func (c *Config) normalizeModels() error {
	if c.Logos.Overrides == nil {
		c.Logos.Overrides = map[string]map[string]any{}
	}
	if c.Engines.VLLM.Overrides == nil {
		c.Engines.VLLM.Overrides = map[string]map[string]any{}
	}
	seen := map[string]bool{}
	for _, item := range c.Logos.Inline {
		var name string
		var inline map[string]any
		switch v := item.(type) {
		case string:
			name = v
		case map[string]any:
			name, _ = v["model"].(string)
			inline = maps.Clone(v)
			delete(inline, "model")
		}
		if name == "" {
			continue
		}
		c.Logos.Capabilities = append(c.Logos.Capabilities, name)
		entry := ModelEntry{Name: strings.TrimSpace(name), Capability: map[string]any{}, Overrides: map[string]any{}}
		maps.Copy(entry.Capability, c.Logos.Overrides[name])
		maps.Copy(entry.Capability, inline)
		maps.Copy(entry.Overrides, c.Engines.VLLM.Overrides[name])
		if entry.Name != "" && !seen[entry.Name] {
			c.Entries = append(c.Entries, entry)
			seen[entry.Name] = true
		}
		if len(inline) > 0 {
			c.Logos.Overrides[name] = inline
		}
	}
	if c.Logos.Inline != nil {
		c.Logos.Configured = slices.Clone(c.Logos.Capabilities)
	}
	for name, ov := range c.Logos.Overrides {
		raw, _ := ov["kv_cache_memory_bytes"].(string)
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if c.Engines.VLLM.Overrides[name] == nil {
			c.Engines.VLLM.Overrides[name] = map[string]any{}
		}
		if _, ok := c.Engines.VLLM.Overrides[name]["kv_cache_memory_bytes"]; !ok {
			c.Engines.VLLM.Overrides[name]["kv_cache_memory_bytes"] = raw
		}
		if _, ok := ov["kv_budget_mb"]; !ok {
			mb, err := MemoryMB(raw)
			if err != nil {
				return fmt.Errorf("%s KV budget: %w", name, err)
			}
			ov["kv_budget_mb"] = mb
		}
	}
	return nil
}
func MemoryMB(raw string) (float64, error) {
	raw = strings.ToUpper(strings.TrimSpace(raw))
	scale := 1.0 / (1024 * 1024)
	if len(raw) > 0 {
		switch raw[len(raw)-1] {
		case 'G':
			scale = 1024
			raw = raw[:len(raw)-1]
		case 'M':
			scale = 1
			raw = raw[:len(raw)-1]
		case 'K':
			scale = 1.0 / 1024
			raw = raw[:len(raw)-1]
		}
	}
	n, err := strconv.ParseFloat(raw, 64)
	return n * scale, err
}
