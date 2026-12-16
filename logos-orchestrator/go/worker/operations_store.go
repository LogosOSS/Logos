package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

func (p Postgres) ReplaceConfig(ctx context.Context, id, expected int64, user *int64, entries []ConfigEntry) (int64, bool, error) {
	tx, e := p.DB.BeginTx(ctx, nil)
	if e != nil {
		return 0, false, e
	}
	defer tx.Rollback()
	if _, e = tx.ExecContext(ctx, `INSERT INTO node_config_state(provider_id) VALUES($1) ON CONFLICT DO NOTHING`, id); e != nil {
		return 0, false, e
	}
	var rev int64
	e = tx.QueryRowContext(ctx, `UPDATE node_config_state SET config_revision=config_revision+1,yaml_imported_at=coalesce(yaml_imported_at,CURRENT_TIMESTAMP) WHERE provider_id=$1 AND config_revision=$2 RETURNING config_revision`, id, expected).Scan(&rev)
	if errors.Is(e, sql.ErrNoRows) {
		e = tx.QueryRowContext(ctx, "SELECT config_revision FROM node_config_state WHERE provider_id=$1", id).Scan(&rev)
		return rev, false, e
	}
	if e != nil {
		return 0, false, e
	}
	if _, e = tx.ExecContext(ctx, `DELETE FROM node_model_config WHERE provider_id=$1`, id); e != nil {
		return 0, false, e
	}
	raw, e := json.Marshal(entries)
	if e != nil {
		return 0, false, e
	}
	_, e = tx.ExecContext(ctx, `INSERT INTO node_model_config(provider_id,model_name,position,capability,overrides,source,updated_by) SELECT $1,entry->>'model_name',idx-1,entry->'capability',entry->'overrides','ui',(SELECT id FROM users WHERE id=$3) FROM jsonb_array_elements($2::jsonb) WITH ORDINALITY AS rows(entry,idx)`, id, string(raw), user)
	if e != nil {
		return 0, false, e
	}
	return rev, true, tx.Commit()
}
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
	problems := configNames(entries)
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
func settingProblems(values map[string]json.RawMessage) []string {
	var failures []string
	for _, k := range slices.Sorted(maps.Keys(values)) {
		raw := values[k]
		reason := ""
		switch k {
		case "global_extra_args":
			var args []string
			if json.Unmarshal(raw, &args) != nil || args == nil || slices.ContainsFunc(args, func(s string) bool { return strings.TrimSpace(s) == "" }) {
				reason = "must be a list of non-empty strings"
			} else if len(args) > 200 {
				reason = "at most 200 arguments"
			} else {
				for i, arg := range args {
					if !strings.HasPrefix(arg, "-") && (i == 0 || !strings.HasPrefix(args[i-1], "-") || strings.Contains(args[i-1], "=")) {
						reason = "every argument starts with - (or is the value of the one before)"
						break
					}
				}
			}
		case "gpu_devices":
			var str string
			if json.Unmarshal(raw, &str) != nil || !operatorGPU.MatchString(strings.TrimSpace(str)) {
				reason = `use "all", "none" or GPU numbers like "0,1"`
			}
		case "auto_reboot_on_stuck_gpu":
			if string(raw) != "true" && string(raw) != "false" {
				reason = "must be true or false"
			}
		case "gpu_poll_interval":
			n, e := strconv.Atoi(string(raw))
			if e != nil || n < 1 || n > 300 {
				reason = "whole seconds from 1 to 300"
			}
		default:
			reason = "unknown setting"
		}
		if reason != "" {
			failures = append(failures, k+": "+reason)
		}
	}
	return failures
}
