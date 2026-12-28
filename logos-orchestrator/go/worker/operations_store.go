package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func (p Postgres) ReplaceSettings(ctx context.Context, id, expected int64, user *int64, settings map[string]json.RawMessage) (int64, bool, error) {
	tx, e := p.DB.BeginTx(ctx, nil)
	if e != nil {
		return 0, false, e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, `INSERT INTO node_settings(provider_id) VALUES($1) ON CONFLICT DO NOTHING`, id); e != nil {
		return 0, false, e
	}
	raw, e := json.Marshal(settings)
	if e != nil {
		return 0, false, e
	}
	var rev int64
	e = tx.QueryRowContext(ctx, `UPDATE node_settings SET settings=$3::jsonb,settings_revision=settings_revision+1,yaml_imported_at=coalesce(yaml_imported_at,CURRENT_TIMESTAMP),updated_by=(SELECT id FROM users WHERE id=$4),updated_at=CURRENT_TIMESTAMP WHERE provider_id=$1 AND settings_revision=$2 RETURNING settings_revision`, id, expected, string(raw), user).Scan(&rev)
	if errors.Is(e, sql.ErrNoRows) {
		e = tx.QueryRowContext(ctx, `SELECT settings_revision FROM node_settings WHERE provider_id=$1`, id).Scan(&rev)
		return rev, false, e
	}
	if e != nil {
		return 0, false, e
	}
	return rev, true, tx.Commit()
}

var operatorGPU = regexp.MustCompile(`^(all|none|[0-9]+(,[0-9]+)*)$`)
var operatorModelGPU = regexp.MustCompile(`(?i)^(all|[0-9]+(\s*,\s*[0-9]+)*)?$`)
var operatorKV = regexp.MustCompile(`(?i)^[0-9]+(\.[0-9]+)?[KMG]?$`)
var operatorKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.\[\]-]*$`)

func validateOperatorEntries(entries []ConfigEntry) []string {
	var problems []string
	for _, entry := range entries {
		label := entry.Model
		if label == "" {
			label = "<blank>"
		}
		for _, k := range slices.Sorted(maps.Keys(entry.Capability)) {
			v := entry.Capability[k]
			text, ok := v.(string)
			n, numeric := v.(json.Number)
			var expected string
			valid := false
			switch k {
			case "tensor_parallel_size":
				i, e := n.Int64()
				valid = numeric && e == nil && i >= 1
				expected = "an integer >= 1"
			case "kv_cache_memory_bytes":
				valid = ok && operatorKV.MatchString(strings.TrimSpace(text))
				expected = `a size like "8G"`
			case "gpu_devices":
				valid = ok && operatorModelGPU.MatchString(strings.TrimSpace(text))
				expected = `a list like "0,1"`
			case "base_residency_mb", "min_context_fraction":
				f, e := n.Float64()
				if k == "base_residency_mb" {
					valid = numeric && e == nil && f > 0
					expected = "a number > 0"
				} else {
					valid = numeric && e == nil && f >= 0 && f <= 1
					expected = "a number from 0 to 1"
				}
			case "nightly_prefix_caching", "nightly_ngram":
				_, valid = v.(bool)
				expected = "a boolean"
			default:
				problems = append(problems, label+": capability key '"+k+"' is not supported")
				continue
			}
			if !valid {
				problems = append(problems, label+": capability '"+k+"' must be "+expected)
			}
		}
		for _, k := range []string{"base_residency_mb", "gpu_devices", "min_context_fraction", "nightly_ngram", "nightly_prefix_caching"} {
			if _, present := entry.Overrides[k]; present {
				problems = append(problems, label+": '"+k+"' belongs in capability, not overrides")
			}
		}
	}
	return append(problems, configWarnings(entries)...)
}

// wholeSettings maps each whole-number node setting to its allowed range.
var wholeSettings = map[string][2]int{
	"gpu_poll_interval":                           {1, 300},
	"gpu_performance_score":                       {1, 10000},
	"heartbeat_interval_seconds":                  {1, 15},
	"reconnect_backoff_seconds":                   {1, 300},
	"status_refresh_interval_seconds":             {1, 300},
	"vllm_metrics_interval_seconds":               {1, 300},
	"flashinfer_loglevel":                         {0, 10},
	"sharded_checkpoint_min_tensor_parallel_size": {2, 64},
	"sharded_checkpoint_max_file_size_bytes":      {1, 1 << 40},
}

// flagSettings are the true-or-false node settings.
var flagSettings = []string{"auto_reboot_on_stuck_gpu", "prefetch_missing_models", "disable_sleep_mode", "nccl_p2p_available", "sharded_checkpoint_enabled", "sharded_checkpoint_convert_on_spawn"}

var (
	ncclLevel      = regexp.MustCompile(`^(?i)(|version|warn|info|trace)$`)
	ncclSubsystems = regexp.MustCompile(`^(?i)\s*(init|coll|p2p|shm|net|graph|tuning|env|alloc)(\s*,\s*(init|coll|p2p|shm|net|graph|tuning|env|alloc))*\s*$|^\s*$`)
	mediaLabel     = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
)

// metalSettings only a Metal worker can use.
var metalSettings = []string{"memory_fraction", "use_paged_attention", "multimodal_mode"}

var multimodalModes = []string{"auto", "text-only-compat", "multimodal-native"}

// knownSetting reports whether a node setting key exists at all.
func knownSetting(k string) bool {
	_, whole := wholeSettings[k]
	return whole || slices.Contains(flagSettings, k) || slices.Contains(metalSettings, k) || slices.Contains([]string{"global_extra_args", "gpu_devices", "nccl_debug", "nccl_debug_subsys", "allowed_media_domains"}, k)
}

// internalHost says whether a host name points into the network of the worker: an IP address written in digits, or a local name.
func internalHost(name string) bool {
	name = strings.ToLower(name)
	labels := strings.Split(name, ".")
	last := labels[len(labels)-1]
	if _, err := strconv.Atoi(last); err == nil {
		return true
	}
	return last == "localhost" || last == "local" || last == "internal" || last == "lan"
}

func mediaDomainsProblem(raw json.RawMessage) string {
	var names []string
	if json.Unmarshal(raw, &names) != nil || names == nil || len(names) > 200 {
		return "must be a list of at most 200 host names"
	}
	for _, name := range names {
		if len(name) > 253 || slices.ContainsFunc(strings.Split(name, "."), func(label string) bool { return !mediaLabel.MatchString(label) }) {
			return "host names only, without scheme, port, path or wildcard"
		}
		if internalHost(name) {
			return "a public host name, not an IP address or a local name"
		}
	}
	return ""
}

func settingProblems(values map[string]json.RawMessage) []string {
	var failures []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		raw := values[k]
		reason := ""
		switch k {
		case "global_extra_args":
			reason = extraArgsProblem(raw)
		case "gpu_devices":
			var str string
			if json.Unmarshal(raw, &str) != nil || !operatorGPU.MatchString(strings.TrimSpace(str)) {
				reason = `use "all", "none" or GPU numbers like "0,1"`
			}
		case "nccl_debug", "nccl_debug_subsys":
			var str string
			pattern := ncclLevel
			if k == "nccl_debug_subsys" {
				pattern = ncclSubsystems
			}
			if json.Unmarshal(raw, &str) != nil || !pattern.MatchString(str) {
				reason = "not a value NCCL accepts"
			}
		case "allowed_media_domains":
			reason = mediaDomainsProblem(raw)
		case "memory_fraction":
			var fraction float64
			if json.Unmarshal(raw, &fraction) != nil || fraction <= 0 || fraction > 1 {
				reason = "a number above 0 and up to 1"
			}
		case "use_paged_attention":
			if string(raw) != "true" && string(raw) != "false" {
				reason = "must be true or false"
			}
		case "multimodal_mode":
			var mode string
			if json.Unmarshal(raw, &mode) != nil || !slices.Contains(multimodalModes, mode) {
				reason = "use " + strings.Join(multimodalModes, ", ")
			}
		default:
			if slices.Contains(flagSettings, k) {
				if string(raw) != "true" && string(raw) != "false" {
					reason = "must be true or false"
				}
				break
			}
			bounds, whole := wholeSettings[k]
			if !whole {
				reason = "unknown setting"
				break
			}
			n, e := strconv.Atoi(string(raw))
			if e != nil || n < bounds[0] || n > bounds[1] {
				unit := "number"
				if k == "gpu_poll_interval" || strings.HasSuffix(k, "_seconds") {
					unit = "seconds"
				}
				reason = fmt.Sprintf("whole %s from %d to %d", unit, bounds[0], bounds[1])
			}
		}
		if reason != "" {
			failures = append(failures, k+": "+reason)
		}
	}
	return failures
}

func extraArgsProblem(raw json.RawMessage) string {
	var args []string
	if json.Unmarshal(raw, &args) != nil || args == nil || slices.ContainsFunc(args, func(s string) bool { return strings.TrimSpace(s) == "" }) {
		return "must be a list of non-empty strings"
	}
	if len(args) > 200 {
		return "at most 200 arguments"
	}
	for i, arg := range args {
		if flag, _, _ := strings.Cut(normalizedArg(arg), "="); flag == trustFlag {
			return "--trust-remote-code is allowed per model only, in the model's own arguments"
		}
		if !strings.HasPrefix(arg, "-") && (i == 0 || !strings.HasPrefix(args[i-1], "-") || strings.Contains(args[i-1], "=")) {
			return "every argument starts with - (or is the value of the one before)"
		}
	}
	return ""
}
