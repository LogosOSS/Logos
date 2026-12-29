package main

import (
	"context"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"logos.local/worker/lane"
	"logos.local/worker/settings"
)

var profileTypes = map[string]string{
	"base_residency_mb": "number", "sleeping_residual_mb": "number", "loaded_vram_mb": "number", "kv_budget_mb": "number", "min_kv_cache_mb": "number", "max_kv_cache_mb": "number", "host_ram_mb": "number", "host_ram_residual_mb": "number", "min_context_fraction": "number",
	"kv_per_token_bytes": "integer", "max_context_length": "integer", "calibration_max_model_len": "integer", "calibration_max_num_seqs": "integer", "tensor_parallel_size": "integer",
	"metal_capacity_floor_mb": "nullable number", "kv_cache_to_max_model_len_pairs": "list", "engine": "text",
}

var engineFields = func() map[string]bool {
	typ := reflect.TypeFor[lane.Options]()
	m := map[string]bool{}
	for i := range typ.NumField() {
		m[typ.Field(i).Tag.Get("json")] = true
	}
	return m
}()

func finiteNumber(v any) (float64, bool) {
	n, err := strconv.ParseFloat(fmt.Sprint(v), 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

func profileValue(key string, v any) (any, bool) {
	switch profileTypes[key] {
	case "text":
		return fmt.Sprint(v), true
	case "list":
		list, ok := v.([]any)
		if !ok {
			return nil, false
		}
		out := []any{}
		for _, it := range list {
			m, _ := it.(map[string]any)
			kv, kok := finiteNumber(m["kv_mb"])
			length, lok := nodeInt(m["max_model_len"])
			if !kok || !lok || kv <= 0 || length <= 0 {
				continue
			}
			p := map[string]any{"kv_mb": kv, "max_model_len": length}
			if n, ok := finiteNumber(m["parallelity"]); ok && n > 0 {
				p["parallelity"] = n
			}
			out = append(out, p)
		}
		if len(out) == 0 {
			return nil, true
		}
		return out, true
	case "integer":
		n, ok := nodeInt(v)
		return n, ok
	case "nullable number":
		if v == nil {
			return nil, true
		}
		fallthrough
	case "number":
		n, ok := finiteNumber(v)
		if key == "min_context_fraction" {
			n = max(0, min(1, n))
		}
		return n, ok
	}
	return nil, false
}

func unknownSetting(key string) string {
	keys := slices.Sorted(maps.Keys(engineFields))
	keys = append(keys, slices.Sorted(maps.Keys(profileTypes))...)
	keys = append(keys, "model_kind")
	best := ""
	bestDist := 4
	// Small edit distances cover misspelled field names without guessing at
	// unrelated operator input.
	for _, k := range keys {
		if len(k)-len(key) > 3 || len(key)-len(k) > 3 {
			continue
		}
		previous := make([]int, len(key)+1)
		for j := range previous {
			previous[j] = j
		}
		for i := range len(k) {
			next := make([]int, len(previous))
			next[0] = i + 1
			for j := range len(key) {
				sub := 0
				if k[i] != key[j] {
					sub = 1
				}
				next[j+1] = min(next[j]+1, previous[j+1]+1, previous[j]+sub)
			}
			previous = next
		}
		d := previous[len(key)]
		if d < bestDist && d*3 <= max(len(k), len(key)) {
			best, bestDist = k, d
		}
	}
	if best != "" {
		return fmt.Sprintf("unknown setting (did you mean %s?)", best)
	}
	return "unknown setting"
}

func validateNodeEntries(raw any) []string {
	list, ok := raw.([]any)
	if !ok {
		return []string{"'entries' must be a list"}
	}
	problems := []string{}
	for _, v := range list {
		row, _ := v.(map[string]any)
		name := stringField(row, "model_name")
		opts := map[string]any{}
		caps, _ := row["capability"].(map[string]any)
		for k, v := range caps {
			if engineFields[k] {
				opts[k] = v
			}
		}
		ov, _ := row["overrides"].(map[string]any)
		for _, fields := range []map[string]any{caps, ov} {
			args, _ := textList(fields["extra_args"])
			if err := parseModelSource(args).validate(); err != nil {
				problems = append(problems, name+": "+err.Error())
			}
		}
		for _, k := range slices.Sorted(maps.Keys(ov)) {
			v := ov[k]
			reason := ""
			switch {
			case engineFields[k]:
				opts[k] = v
			case profileTypes[k] != "":
				if _, ok := profileValue(k, v); !ok {
					reason = "must be a " + profileTypes[k]
					if profileTypes[k] == "integer" {
						reason = "must be an integer"
					}
					if profileTypes[k] == "nullable number" {
						reason = "must be a number or null"
					}
				}
			case k == "model_kind":
				if _, ok := v.(string); !ok {
					reason = "must be a string"
				}
			default:
				reason = unknownSetting(k)
			}
			if reason != "" {
				problems = append(problems, fmt.Sprintf("%s: %s: %s", name, k, reason))
			}
		}
		if _, err := lane.Decode(map[string]any{"model": "validation", "vllm_config": opts}); err != nil {
			problems = append(problems, name+": "+err.Error())
		}
	}
	return problems
}

func effectiveOverrides(cfg *settings.Config, name string) map[string]any {
	result := map[string]any{}
	for k, v := range cfg.Profiles[name] {
		if _, ok := profileTypes[k]; ok {
			result[k] = v
		}
	}
	for k, v := range cfg.Logos.Overrides[name] {
		if _, ok := profileTypes[k]; ok {
			result[k] = v
		}
	}
	for k, v := range cfg.Engines.VLLM.Overrides[name] {
		if _, ok := profileTypes[k]; ok && !engineFields[k] {
			result[k] = v
		}
	}
	return result
}

// Each TP measurement covers the entire process tree, including host-resident shards.
func probeHostRAM(p map[string]any, tp int) float64 {
	if tp <= 0 {
		tp, _ = nodeInt(p["tensor_parallel_size"])
	}
	entries, _ := p["calibrations_by_tp"].([]any)
	for _, entry := range entries {
		run, _ := entry.(map[string]any)
		if n, ok := nodeInt(run["tp"]); ok && n > 0 && n == tp {
			if mb, valid := finiteNumber(run["host_ram_mb"]); valid && mb > 0 {
				return mb
			}
		}
	}
	return 0
}

func (e *laneEngine) hostRAMForLoadLocked(name string, tp int) float64 {
	return e.profileHostRAMLocked(name, tp, 0)
}

func (e *laneEngine) profileHostRAMLocked(name string, tp int, beforeSleep float64) float64 {
	p := e.profiles[name]
	if value, set := effectiveOverrides(&e.cfg, name)["host_ram_mb"]; set {
		if mb, ok := finiteNumber(value); ok {
			return max(beforeSleep, mb)
		}
	}
	probe := probeHostRAM(p, tp)
	resident, _ := nodeInt(p["host_resident_bytes"])
	shards := float64(max(0, resident)) / mib
	if beforeSleep > 0 {
		return max(beforeSleep, probe, shards)
	}
	mb, _ := finiteNumber(p["host_ram_mb"])
	if measured := max(mb, probe); measured > 0 {
		return measured
	}
	return shards
}

func importHostRAM(p map[string]any) {
	// Shared calibrations carry only the per-TP samples. The worker's own high-water mark may be larger.
	mb, valid := finiteNumber(p["host_ram_mb"])
	if !valid || mb <= 0 {
		mb = 0
		delete(p, "host_ram_mb")
	}
	if awake := max(mb, probeHostRAM(p, 0)); awake > 0 {
		p["host_ram_mb"] = awake
	}
	if bytes, ok := nodeInt(p["host_resident_bytes"]); ok && bytes > 0 {
		p["host_resident_bytes"] = bytes
	} else {
		delete(p, "host_resident_bytes")
	}
}

func mergeMeasurement(profile, measured map[string]any) {
	stale := profile["calibration_stale"] == true
	for k, v := range measured {
		if v == nil && k != "sleeping_residual_mb" {
			continue
		}
		if k == "host_ram_mb" {
			sample, ok := finiteNumber(v)
			if !ok || sample <= 0 {
				continue
			}
			if !stale {
				sample = max(sample, number(profile[k]))
			}
			v = sample
		}
		profile[k] = v
	}
}

func (e *laneEngine) overlayLocked(name string) {
	p := e.profiles[name]
	if p == nil {
		p = map[string]any{}
		e.profiles[name] = p
	}
	if p["engine"] == nil {
		p["engine"] = "vllm"
	}
	ov := effectiveOverrides(&e.cfg, name)
	for k, v := range ov {
		if value, ok := profileValue(k, v); ok {
			p[k] = value
		}
	}
	p["overridden_fields"] = slices.Sorted(maps.Keys(ov))
	if len(ov) == 0 {
		p["overridden_fields"] = []string{}
	}
}

func (e *laneEngine) announceLocked() {
	for _, model := range e.cfg.Logos.Configured {
		if n, ok := finiteNumber(e.profiles[model]["base_residency_mb"]); ok && n > 0 && !slices.Contains(e.cfg.Logos.Capabilities, model) {
			e.cfg.Logos.Capabilities = append(e.cfg.Logos.Capabilities, model)
		}
	}
}

func (e *laneEngine) syncProfilesLocked(rows map[string]any) []string {
	changed := []string{}
	if e.central.stored == nil {
		e.central.stored = map[string]map[string]any{}
	}
	for _, name := range slices.Sorted(maps.Keys(rows)) {
		incoming, ok := rows[name].(map[string]any)
		if !ok || e.calibrating && e.calibratingModel == name {
			continue
		}
		record := e.profiles[name]
		revision, _ := nodeInt(incoming["sync_revision"])
		currentRevision, _ := nodeInt(record["sync_revision"])
		if record != nil && revision <= currentRevision {
			if revision < currentRevision || record["calibration_origin"] == "local" && record["calibration_id"] == nil {
				continue
			}
			modified := false
			for _, k := range []string{"calibration_id", "calibration_origin", "calibration_stale"} {
				if !reflect.DeepEqual(incoming[k], record[k]) {
					record[k] = incoming[k]
					modified = true
				}
			}
			if !modified {
				continue
			}
		} else {
			record = maps.Clone(incoming)
			importHostRAM(record)
			e.central.stored[name] = maps.Clone(record)
			if record["residency_source"] == "calibrated" && record["enforce_eager_at_calibration"] == nil {
				record["enforce_eager_at_calibration"] = true
			}
			e.profiles[name] = record
			e.overlayLocked(name)
		}
		changed = append(changed, name)
	}
	e.announceLocked()
	return changed
}

func entrySource(entry settings.ModelEntry) modelSource {
	args, _ := textList(modelPlan(entry, nil)["extra_args"])
	return parseModelSource(args)
}

func (e *laneEngine) applyConfigLocked(entries []settings.ModelEntry, revision int, boot bool) {
	// Keep the received entries as calibration input. Only the serving copy
	// receives derived KV budgets and normalized fields.
	prior := map[string]map[string]any{}
	for name := range e.profiles {
		prior[name] = effectiveOverrides(&e.cfg, name)
	}
	previous := map[string]modelSource{}
	for _, entry := range e.cfg.Entries {
		previous[entry.Name] = entrySource(entry)
	}
	e.cfg.Entries = entries
	caps := map[string]map[string]any{}
	names := make([]string, 0, len(entries))
	ov := maps.Clone(e.cfg.Engines.VLLM.Overrides)
	if ov == nil {
		ov = map[string]map[string]any{}
	}
	for _, entry := range entries {
		name := entry.Name
		names = append(names, name)
		if len(entry.Capability) > 0 {
			caps[name] = maps.Clone(entry.Capability)
		}
		if len(entry.Overrides) > 0 {
			ov[name] = maps.Clone(entry.Overrides)
		} else {
			delete(ov, name)
		}
		if kv := strings.TrimSpace(stringField(entry.Capability, "kv_cache_memory_bytes")); kv != "" {
			if ov[name] == nil {
				ov[name] = map[string]any{}
			}
			if _, set := ov[name]["kv_cache_memory_bytes"]; !set {
				ov[name]["kv_cache_memory_bytes"] = kv
			}
			if _, set := caps[name]["kv_budget_mb"]; !set {
				if n, err := settings.MemoryMB(kv); err == nil {
					caps[name]["kv_budget_mb"] = n
				}
			}
		}
	}
	if !boot {
		var fetch []string
		for _, entry := range entries {
			// A folder can be selected after connecting the repository.
			old, present := previous[entry.Name]
			next := entrySource(entry)
			changed := old.subfolder != next.subfolder || next.subfolder != "" && old.revision != next.revision
			if !present || changed {
				fetch = append(fetch, entry.Name)
			}
			if p := e.profiles[entry.Name]; present && changed && p != nil {
				p["calibration_stale"] = true
				delete(p, "calibration_unsupported")
				delete(p, "calibration_unsupported_reason")
			}
		}
		e.enqueueModelsLocked(fetch)
	}
	e.cfg.Logos.Configured = names
	e.cfg.Logos.Overrides = caps
	e.cfg.Engines.VLLM.Overrides = ov
	if boot {
		e.cfg.Logos.Capabilities = slices.Clone(names)
	} else {
		e.cfg.Logos.Capabilities = slices.DeleteFunc(slices.Clone(e.cfg.Logos.Capabilities), func(name string) bool { return !slices.Contains(names, name) })
	}
	for name, old := range prior {
		current := effectiveOverrides(&e.cfg, name)
		for k := range old {
			if _, present := current[k]; !present {
				e.profiles[name][k] = e.central.stored[name][k]
				if k == "base_residency_mb" {
					e.profiles[name]["residency_source"] = e.central.stored[name]["residency_source"]
				}
			}
		}
	}
	if !boot {
		for _, name := range names {
			e.overlayLocked(name)
		}
		e.announceLocked()
	}
	e.configRevision = revision
}

// A removed profile override reveals the measurement stored beneath it. The
// last local snapshot may predate a calibration that the core just adopted.
func (e *laneEngine) fetchRemovedOverrides(ctx context.Context, entries []settings.ModelEntry, revision int) {
	e.mu.Lock()
	if revision <= e.configRevision || e.calibrating {
		e.mu.Unlock()
		return
	}
	byName := make(map[string]settings.ModelEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	removed := map[string]bool{}
	for name := range e.profiles {
		entry := byName[name]
		for key := range effectiveOverrides(&e.cfg, name) {
			if _, manual := e.cfg.Profiles[name][key]; manual {
				continue
			}
			if _, present := entry.Capability[key]; present {
				continue
			}
			if key == "kv_budget_mb" && stringField(entry.Capability, "kv_cache_memory_bytes") != "" {
				continue
			}
			if _, present := entry.Overrides[key]; present && !engineFields[key] {
				continue
			}
			removed[name] = true
			break
		}
	}
	if len(removed) == 0 {
		e.mu.Unlock()
		return
	}
	cfg := bridgeConfig{URL: e.cfg.Logos.URL, Key: e.cfg.Logos.Key, AllowInsecureHTTP: e.cfg.Logos.Insecure}
	fields := e.keyFieldsLocked()
	oldRevision := e.configRevision
	e.mu.Unlock()
	body, _, err := cfg.corePost(ctx, "model-profiles", fields)
	rows, _ := body["profiles"].(map[string]any)
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.configRevision != oldRevision {
		return
	}
	for name := range removed {
		record, _ := rows[name].(map[string]any)
		if e.central.stored == nil {
			e.central.stored = map[string]map[string]any{}
		}
		incoming, _ := nodeInt(record["sync_revision"])
		current, _ := nodeInt(e.central.stored[name]["sync_revision"])
		if err != nil || record == nil {
			delete(e.central.stored, name)
		} else if incoming >= current {
			refreshed := maps.Clone(record)
			importHostRAM(refreshed)
			e.central.stored[name] = refreshed
		}
	}
}
