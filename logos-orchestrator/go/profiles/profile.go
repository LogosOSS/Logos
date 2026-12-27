// Package profiles resolves central GPU calibration records for worker startup.
package profiles

import (
	"encoding/json"
	"maps"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Profile preserves unknown worker fields across database round trips.
type Profile = map[string]json.RawMessage

type Record struct {
	Provider                            int64
	Revision                            int64
	Calibration                         *int64
	Source                              *int64
	LinkedKey, ReportedKey, Fingerprint *string
	LinkedFingerprint, LinkedVersion    *string
	Invalidated                         bool
	Profile, Capability, Overrides      Profile
}

func intField(raw json.RawMessage) int64 {
	v := strings.TrimSpace(string(raw))
	if strings.HasPrefix(v, "\"") {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return 0
		}
		v = strings.TrimSpace(text)
	}
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}
func number(raw json.RawMessage) (float64, bool) {
	text := strings.TrimSpace(string(raw))
	if strings.HasPrefix(text, "\"") {
		if json.Unmarshal(raw, &text) != nil {
			return 0, false
		}
	}
	n, err := strconv.ParseFloat(text, 64)
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

var memoryQuantity = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?[KMG]?$`)

func memoryMB(raw json.RawMessage) (float64, bool) {
	text := string(raw)
	if strings.HasPrefix(text, "\"") {
		if json.Unmarshal(raw, &text) != nil {
			return 0, false
		}
	}
	text = strings.ToUpper(strings.TrimSpace(text))
	if !memoryQuantity.MatchString(text) {
		return 0, false
	}
	multiplier := 1.0 / (1024 * 1024)
	switch text[len(text)-1] {
	case 'K':
		multiplier = 1.0 / 1024
		text = text[:len(text)-1]
	case 'M':
		multiplier = 1
		text = text[:len(text)-1]
	case 'G':
		multiplier = 1024
		text = text[:len(text)-1]
	}
	n, err := strconv.ParseFloat(text, 64)
	return n * multiplier, err == nil
}

type Selection struct {
	KV          float64
	HasKV       bool
	Context, TP int64
}

func Chosen(capability, overrides Profile) Selection {
	field := func(key string) json.RawMessage {
		if raw, ok := capability[key]; ok {
			return raw
		}
		return overrides[key]
	}
	kv, ok := memoryMB(field("kv_cache_memory_bytes"))
	return Selection{KV: kv, HasKV: ok, Context: intField(field("max_model_len")), TP: intField(field("tensor_parallel_size"))}
}
func (s Selection) measurement(profile Profile) (Profile, bool) {
	if s.TP <= 0 {
		return profile, true
	}
	var byTP []Profile
	_ = json.Unmarshal(profile["calibrations_by_tp"], &byTP)
	if len(byTP) == 0 {
		own := intField(profile["tensor_parallel_size"])
		return profile, own <= 0 || own == s.TP
	}
	for _, run := range byTP {
		if intField(run["tp"]) == s.TP {
			return run, true
		}
	}
	return nil, false
}

// Covered rejects selections outside a known envelope or measured TP sweep.
func (s Selection) Covered(profile Profile) bool {
	m, ok := s.measurement(profile)
	if !ok {
		return false
	}
	low, hasLow := number(m["min_kv_cache_mb"])
	high, hasHigh := number(m["max_kv_cache_mb"])
	const epsilon = 1e-6
	if s.HasKV && hasLow && hasHigh && (s.KV < low-epsilon || s.KV > high+epsilon) {
		return false
	}
	if s.Context <= 0 {
		return true
	}
	var pairs []Profile
	_ = json.Unmarshal(m["kv_cache_to_max_model_len_pairs"], &pairs)
	sweep := false
	var best int64
	for _, p := range pairs {
		length := intField(p["max_model_len"])
		if length <= 0 {
			continue
		}
		sweep = true
		mb, _ := number(p["kv_mb"])
		if !s.HasKV || mb <= s.KV+epsilon {
			best = max(best, length)
		}
	}
	return !sweep || best >= s.Context
}

func (r Record) Effective() Profile {
	p := maps.Clone(r.Profile)
	if p == nil {
		p = Profile{}
	}
	// Only the linked measurement identifies the engine that took it.
	delete(p, "calibration_runtime")
	if raw := p["calibrated_footprint_mb"]; len(raw) > 0 && string(raw) != "null" {
		p["base_residency_mb"] = raw
	}
	p["sync_revision"] = json.RawMessage(strconv.FormatInt(r.Revision, 10))
	if r.Calibration == nil || r.Invalidated {
		return p
	}
	origin := "shared"
	switch {
	case r.LinkedKey == nil:
		origin = "legacy"
	case r.Source != nil && *r.Source == r.Provider:
		origin = "local"
	}
	stale := r.LinkedKey == nil || r.ReportedKey != nil && *r.ReportedKey != "" && *r.ReportedKey != *r.LinkedKey
	if !stale && !Chosen(r.Capability, r.Overrides).Covered(p) {
		var own string
		_ = json.Unmarshal(p["config_fingerprint"], &own)
		stale = own == "" || r.Fingerprint == nil || *r.Fingerprint != own
	}
	p["calibration_id"] = json.RawMessage(strconv.FormatInt(*r.Calibration, 10))
	p["calibration_origin"] = json.RawMessage(strconv.Quote(origin))
	p["calibration_stale"] = json.RawMessage(strconv.FormatBool(stale))
	if r.LinkedFingerprint != nil && *r.LinkedFingerprint != "" && r.LinkedVersion != nil && *r.LinkedVersion != "" {
		p["calibration_runtime"], _ = json.Marshal(map[string]string{
			"config_fingerprint": *r.LinkedFingerprint,
			"vllm_version":       *r.LinkedVersion,
		})
	}
	return p
}
