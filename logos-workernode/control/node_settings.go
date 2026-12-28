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
}

var intSettings = map[string]intSetting{
	"gpu_poll_interval":               {1, 300, true, func(c *settings.Config) *int { return &c.Worker.Poll }},
	"gpu_performance_score":           {1, 10000, false, func(c *settings.Config) *int { return &c.Worker.Performance }},
	"heartbeat_interval_seconds":      {1, 15, true, func(c *settings.Config) *int { return &c.Logos.Heartbeat }},
	"reconnect_backoff_seconds":       {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Reconnect }},
	"status_refresh_interval_seconds": {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Refresh }},
	"vllm_metrics_interval_seconds":   {1, 300, true, func(c *settings.Config) *int { return &c.Logos.Metrics }},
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
		if source := parseModelSource(args); source.trust || source.invalid {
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
	case "auto_reboot_on_stuck_gpu":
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
	current := map[string]any{"global_extra_args": e.cfg.Engines.VLLM.Args, "gpu_devices": e.cfg.Worker.GPUs, "auto_reboot_on_stuck_gpu": e.cfg.Worker.AutoReboot}
	keys := []string{"auto_reboot_on_stuck_gpu", "global_extra_args", "gpu_devices"}
	for key, spec := range intSettings {
		current[key] = *spec.field(&e.cfg)
		keys = append(keys, key)
	}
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
		case "auto_reboot_on_stuck_gpu":
			e.cfg.Worker.AutoReboot = want.(bool)
			restart = append(restart, key)
		default:
			spec := intSettings[key]
			*spec.field(&e.cfg) = want.(int)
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
