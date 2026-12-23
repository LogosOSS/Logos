// Package billingcounts maps provider token usage to the PostgreSQL billing vocabulary.
package billingcounts

import (
	"encoding/json"
	"iter"
	"maps"
	"math"
	"strings"
)

type Counts map[string]int64

func firstScalar(values ...json.RawMessage) string {
	for _, raw := range values {
		if len(raw) == 0 {
			continue
		}
		switch raw[0] {
		case '"':
			if s := textOf(raw); s != "" {
				return s
			}
		case '{', '[', 'n':
		default:
			return string(raw)
		}
	}
	return ""
}

var aliases = map[string]string{
	"input_tokens": "prompt_tokens", "inputTokens": "prompt_tokens", "promptTokens": "prompt_tokens", "promptTokenCount": "prompt_tokens",
	"output_tokens": "completion_tokens", "outputTokens": "completion_tokens", "completionTokens": "completion_tokens", "candidatesTokenCount": "completion_tokens",
	"totalTokens": "total_tokens", "totalTokenCount": "total_tokens",
	"prompt_cache_hit_tokens": "prompt_cached_tokens", "promptCacheHitTokens": "prompt_cached_tokens", "promptCacheMissTokens": "prompt_cache_miss_tokens",
	"cache_read_input_tokens": "prompt_cached_tokens", "cacheReadInputTokens": "prompt_cached_tokens",
	"cache_creation_input_tokens": "prompt_cache_write_tokens", "cacheCreationInputTokens": "prompt_cache_write_tokens", "cacheWriteInputTokens": "prompt_cache_write_tokens",
	"cachedContentTokenCount": "prompt_cached_tokens", "thoughtsTokenCount": "completion_reasoning_tokens",
	"cache_read_input_audio_tokens": "prompt_cache_read_audio_tokens", "cache_creation_input_audio_tokens": "prompt_cache_write_audio_tokens",
}

var detailPrefixes = map[string]string{
	"prompt_tokens_details": "prompt_", "input_tokens_details": "prompt_",
	"completion_tokens_details": "completion_", "output_tokens_details": "completion_",
}

func DetailGroups() iter.Seq2[string, string] { return maps.All(detailPrefixes) }

// ServiceTier reads optional provider metadata for pricing. An invalid value
// must not select a different tariff or invalidate the usage transaction.
func ServiceTier(raw json.RawMessage) string {
	tier := textOf(raw)
	if strings.ContainsRune(tier, 0) {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(tier))
}

func putCount(counts Counts, key string, raw json.RawMessage) {
	// PostgreSQL JSONB cannot represent NUL. Keep the other measurements
	// without folding the invalid name into a real billing counter.
	if strings.ContainsRune(key, 0) {
		return
	}
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > counts[key] {
		counts[key] = n
	}
}

func Normalize(raw map[string]json.RawMessage) Counts {
	if len(raw) == 0 {
		return nil
	}
	out := Counts{}
	for name, value := range raw {
		if prefix, ok := detailPrefixes[name]; ok {
			for detail, part := range objectOf(value) {
				putCount(out, prefix+detail, part)
			}
			continue
		}
		switch name {
		case "approximate_total", "eval_count", "eval_duration", "load_duration", "prompt_eval_count", "prompt_eval_duration", "total_duration",
			"usage_estimated", "provider_delivered_nothing":
			continue
		case "cache_read_input_tokens", "cacheReadInputTokens", "cache_creation_input_tokens", "cacheCreationInputTokens", "cacheWriteInputTokens":
			out["usage_shape_disjoint"] = 1
		}
		if strings.Contains(name, "/s") || strings.HasPrefix(name, "billed_") {
			continue
		}
		if mapped, ok := aliases[name]; ok {
			name = mapped
		}
		putCount(out, name, value)
	}
	normalizeCacheWrites(raw, out)
	for _, field := range []struct {
		key                 string
		audio, image, video string
	}{
		{"promptTokensDetails", "prompt_audio_tokens", "prompt_image_tokens", ""},
		{"candidatesTokensDetails", "completion_audio_tokens", "completion_image_tokens", "completion_video_tokens"},
		{"cacheTokensDetails", "prompt_cache_read_audio_tokens", "", ""},
	} {
		for _, rawDetail := range arrayOf(raw[field.key]) {
			detail := objectOf(rawDetail)
			var name string
			switch strings.ToUpper(textOf(detail["modality"])) {
			case "AUDIO":
				name = field.audio
			case "IMAGE":
				name = field.image
			case "VIDEO":
				name = field.video
			}
			if name != "" {
				putCount(out, name, detail["tokenCount"])
			}
		}
	}
	visible, hasVisible := TokenCount(raw["candidatesTokenCount"])
	reasoning, hasReasoning := TokenCount(raw["thoughtsTokenCount"])
	if hasVisible && hasReasoning && visible <= math.MaxInt64-reasoning {
		out["completion_tokens"] = visible + reasoning
	}
	return out
}

func TokenCount(raw json.RawMessage) (int64, bool) {
	var n int64
	valid := len(raw) > 0 && raw[0] != 'n' && json.Unmarshal(raw, &n) == nil && n >= 0
	return n, valid
}

// A single missing or zero component cannot establish that the provider delivered no tokens.
func ReportedZero(reported jsonObject, counts Counts, zeroInput bool) bool {
	for name, count := range counts {
		if name != "usage_shape_disjoint" && count > 0 {
			return false
		}
	}
	var output bool
	for name, raw := range reported {
		if count, valid := TokenCount(raw); !valid || count != 0 {
			continue
		}
		if alias, ok := aliases[name]; ok {
			name = alias
		}
		switch name {
		case "total_tokens":
			return true
		case "prompt_tokens":
			zeroInput = true
		case "completion_tokens":
			output = true
		}
	}
	return zeroInput && output
}

func normalizeCacheWrites(raw jsonObject, out Counts) {
	if split := objectOf(raw["cache_creation"]); split != nil {
		out["usage_shape_disjoint"] = 1
		if n, ok := TokenCount(split["ephemeral_5m_input_tokens"]); ok {
			out["prompt_cache_write_tokens"] = n
		}
		if n, ok := TokenCount(split["ephemeral_1h_input_tokens"]); ok {
			out["prompt_cache_write_1h_tokens"] = n
		}
	}
	var ordinary, hourly int64
	haveDetails := false
	for _, part := range arrayOf(raw["cacheDetails"]) {
		detail := objectOf(part)
		n, ok := TokenCount(detail["inputTokens"])
		if !ok || n > math.MaxInt32 {
			continue
		}
		switch strings.ToUpper(firstScalar(detail["cacheTtl"], detail["ttl"])) {
		case "PT1H", "1H", "3600", "3600S":
			hourly += n
		default:
			ordinary += n
		}
		haveDetails = true
	}
	if haveDetails {
		out["prompt_cache_write_tokens"] = max(ordinary, out["prompt_cache_write_tokens"]-hourly)
		out["prompt_cache_write_1h_tokens"] = hourly
	}
}

type jsonObject = map[string]json.RawMessage

func objectOf(raw json.RawMessage) jsonObject {
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var object jsonObject
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil
	}
	return object
}

func textOf(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '"' {
		return ""
	}
	var value string
	_ = json.Unmarshal(raw, &value)
	return value
}

func arrayOf(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 || raw[0] != '[' {
		return nil
	}
	var parts []json.RawMessage
	_ = json.Unmarshal(raw, &parts)
	return parts
}
