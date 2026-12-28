package main

import (
	"encoding/json"
	"fmt"
	"log"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"logos.local/worker/settings"
)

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
	case "gpu_poll_interval":
		switch v.(type) {
		case int, json.Number, float64:
			n, ok := nodeInt(v)
			return n, ok && n >= 1 && n <= 300
		}
	case "gpu_performance_score":
		switch v.(type) {
		case int, json.Number, float64:
			n, ok := nodeInt(v)
			return n, ok && n >= 1 && n <= 10000
		}
	}
	return nil, false
}

func (e *laneEngine) applySettingsLocked(values map[string]any, revision int) []string {
	var restart = []string{}
	current := map[string]any{"global_extra_args": e.cfg.Engines.VLLM.Args, "gpu_devices": e.cfg.Worker.GPUs, "auto_reboot_on_stuck_gpu": e.cfg.Worker.AutoReboot, "gpu_poll_interval": e.cfg.Worker.Poll, "gpu_performance_score": e.cfg.Worker.Performance}
	for _, key := range []string{"auto_reboot_on_stuck_gpu", "global_extra_args", "gpu_devices", "gpu_performance_score", "gpu_poll_interval"} {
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
		case "gpu_poll_interval":
			e.cfg.Worker.Poll = want.(int)
			restart = append(restart, key)
		case "gpu_performance_score":
			e.cfg.Worker.Performance = want.(int)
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
