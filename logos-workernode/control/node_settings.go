package main

import (
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"logos.local/worker/settings"
)

// A whole-number node setting: its allowed range, its place in the config and
// whether only the next worker start puts a new value into effect.
type intSetting struct {
	min, max int
	restart  bool
	field    func(*settings.Config) *int
	wide     func(*settings.Config) *int64
}

func (s intSetting) read(c *settings.Config) int {
	if s.wide != nil {
		return int(*s.wide(c))
	}
	return *s.field(c)
}

func (s intSetting) write(c *settings.Config, n int) {
	if s.wide != nil {
		*s.wide(c) = int64(n)
		return
	}
	*s.field(c) = n
}

var intSettings = map[string]intSetting{
	"gpu_poll_interval":                           {1, 300, true, func(c *settings.Config) *int { return &c.Worker.Poll }, nil},
	"gpu_performance_score":                       {1, 10000, false, func(c *settings.Config) *int { return &c.Worker.Performance }, nil},
	"heartbeat_interval_seconds":                  {1, 15, true, func(c *settings.Config) *int { return &c.Logos.Heartbeat }, nil},
	"reconnect_backoff_seconds":                   {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Reconnect }, nil},
	"status_refresh_interval_seconds":             {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Refresh }, nil},
	"vllm_metrics_interval_seconds":               {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Metrics }, nil},
	"flashinfer_loglevel":                         {0, 10, false, func(c *settings.Config) *int { return &c.Engines.VLLM.FlashinferLogLevel }, nil},
	"sharded_checkpoint_min_tensor_parallel_size": {2, 64, false, func(c *settings.Config) *int { return &c.Engines.VLLM.ShardMinTP }, nil},
	"sharded_checkpoint_max_file_size_bytes":      {1, 1 << 40, false, nil, func(c *settings.Config) *int64 { return &c.Engines.VLLM.ShardBytes }},
}

// A true-or-false node setting; restart as for intSetting.
type boolSetting struct {
	restart bool
	field   func(*settings.Config) *bool
}

var boolSettings = map[string]boolSetting{
	"auto_reboot_on_stuck_gpu":            {true, func(c *settings.Config) *bool { return &c.Worker.AutoReboot }},
	"prefetch_missing_models":             {false, func(c *settings.Config) *bool { return &c.Worker.Prefetch }},
	"disable_sleep_mode":                  {false, func(c *settings.Config) *bool { return &c.Engines.VLLM.DisableSleep }},
	"nccl_p2p_available":                  {false, func(c *settings.Config) *bool { return &c.Engines.VLLM.NCCLP2P }},
	"sharded_checkpoint_enabled":          {false, func(c *settings.Config) *bool { return &c.Engines.VLLM.Shard }},
	"sharded_checkpoint_convert_on_spawn": {false, func(c *settings.Config) *bool { return &c.Engines.VLLM.ConvertOnSpawn }},
}

// A text node setting that the worker normalizes: nccl_debug and
// nccl_debug_subsys. normalize returns the stored form and whether it is valid.
type textSetting struct {
	normalize func(string) (string, bool)
	field     func(*settings.Config) *string
}

var ncclLevels = []string{"", "VERSION", "WARN", "INFO", "TRACE"}
var ncclSubsystems = []string{"INIT", "COLL", "P2P", "SHM", "NET", "GRAPH", "TUNING", "ENV", "ALLOC"}

var textSettings = map[string]textSetting{
	"nccl_debug": {func(v string) (string, bool) {
		v = strings.ToUpper(strings.TrimSpace(v))
		return v, slices.Contains(ncclLevels, v)
	}, func(c *settings.Config) *string { return &c.Engines.VLLM.NCCLDebug }},
	"nccl_debug_subsys": {func(v string) (string, bool) {
		v = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(v), " ", ""))
		if v == "" {
			return v, true
		}
		for name := range strings.SplitSeq(v, ",") {
			if !slices.Contains(ncclSubsystems, name) {
				return "", false
			}
		}
		return v, true
	}, func(c *settings.Config) *string { return &c.Engines.VLLM.NCCLSubsystem }},
}

var mediaHost = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// mediaDomains accepts bare ASCII host names only, as config.yml does.
func mediaDomains(v any) ([]string, bool) {
	names, ok := textList(v)
	if !ok || len(names) > 200 {
		return nil, false
	}
	out := []string{}
	for _, name := range names {
		if len(name) > 253 {
			return nil, false
		}
		for label := range strings.SplitSeq(name, ".") {
			if !mediaHost.MatchString(label) {
				return nil, false
			}
		}
		if lower := strings.ToLower(name); !slices.Contains(out, lower) {
			out = append(out, lower)
		}
	}
	return out, true
}

var gpuPool = regexp.MustCompile(`^(all|none|[0-9]+(,[0-9]+)*)$`)

func nodeInt(value any) (int, bool) {
	switch x := value.(type) {
	case int:
		return x, true
	case json.Number:
		n, err := strconv.Atoi(x.String())
		return n, err == nil
	case float64:
		n := int(x)
		return n, float64(n) == x
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

func textList(value any) ([]string, bool) {
	switch v := value.(type) {
	case []string:
		return v, true
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

func nodeSetting(key string, v any) (any, bool) {
	switch key {
	case "global_extra_args":
		args, ok := textList(v)
		if source := parseModelSource(args); source.trust || source.subfolder != "" || source.validate() != nil {
			return nil, false
		}
		for _, arg := range args {
			if strings.TrimSpace(arg) == "" {
				return nil, false
			}
		}
		return args, ok
	case "gpu_devices":
		s, ok := v.(string)
		return s, ok && gpuPool.MatchString(strings.TrimSpace(s))
	}
	if spec, text := textSettings[key]; text {
		str, isString := v.(string)
		if !isString {
			return nil, false
		}
		out, ok := spec.normalize(str)
		return out, ok
	}
	if key == "allowed_media_domains" {
		return mediaDomains(v)
	}
	if _, flag := boolSettings[key]; flag {
		b, ok := v.(bool)
		return b, ok
	}
	if spec, whole := intSettings[key]; whole {
		switch v.(type) {
		case int, json.Number, float64:
			n, ok := nodeInt(v)
			return n, ok && n >= spec.min && n <= spec.max
		}
	}
	return nil, false
}

func (e *laneEngine) applySettingsLocked(values map[string]any, revision int) []string {
	var restart = []string{}
	current := map[string]any{"global_extra_args": e.cfg.Engines.VLLM.Args, "gpu_devices": e.cfg.Worker.GPUs}
	keys := []string{"global_extra_args", "gpu_devices"}
	for key, spec := range boolSettings {
		current[key] = *spec.field(&e.cfg)
		keys = append(keys, key)
	}
	for key, spec := range intSettings {
		current[key] = spec.read(&e.cfg)
		keys = append(keys, key)
	}
	for key, spec := range textSettings {
		current[key] = *spec.field(&e.cfg)
		keys = append(keys, key)
	}
	current["allowed_media_domains"] = append([]string{}, e.cfg.Engines.VLLM.Domains...)
	keys = append(keys, "allowed_media_domains")
	slices.Sort(keys)
	for _, key := range keys {
		want, overridden := values[key]
		if overridden {
			var usable bool
			want, usable = nodeSetting(key, want)
			if !usable {
				log.Printf("Ignoring unusable node setting %s", key)
				continue
			}
		} else {
			var restore bool
			want, restore = e.settingsBaseline[key]
			if !restore {
				continue
			}
			delete(e.settingsBaseline, key)
		}
		if reflect.DeepEqual(want, current[key]) {
			continue
		}
		if _, set := e.settingsBaseline[key]; overridden && !set {
			e.settingsBaseline[key] = current[key]
		}
		switch key {
		case "global_extra_args":
			e.cfg.Engines.VLLM.Args = want.([]string)
		case "gpu_devices":
			e.cfg.Worker.GPUs = want.(string)
		case "allowed_media_domains":
			e.cfg.Engines.VLLM.Domains = want.([]string)
			restart = append(restart, key)
		default:
			if text, isText := textSettings[key]; isText {
				*text.field(&e.cfg) = want.(string)
				break
			}
			if flag, isFlag := boolSettings[key]; isFlag {
				*flag.field(&e.cfg) = want.(bool)
				if flag.restart {
					restart = append(restart, key)
				}
				break
			}
			spec := intSettings[key]
			spec.write(&e.cfg, want.(int))
			if spec.restart {
				restart = append(restart, key)
			}
		}
	}
	e.settingsRevision = revision
	return restart
}

func nodeEntries(raw any) ([]settings.ModelEntry, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("Logos node-config response has no entries list")
	}
	entries := make([]settings.ModelEntry, 0, len(list))
	for _, item := range list {
		row, _ := item.(map[string]any)
		name := strings.TrimSpace(stringField(row, "model_name"))
		if name == "" {
			return nil, fmt.Errorf("Logos node-config response has an entry without a model_name")
		}
		caps, _ := row["capability"].(map[string]any)
		ov, _ := row["overrides"].(map[string]any)
		entries = append(entries, settings.ModelEntry{Name: name, Capability: caps, Overrides: ov})
	}
	return entries, nil
}
