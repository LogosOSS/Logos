package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

// Counts use the same names that logos_price_usage and the orchestrator store.
type usage map[string]int64

type capture struct {
	image                                 *imageUsage
	meter                                 *operationMeter
	counts                                usage
	tier, providerError, eventType        string
	eventStream, final, terminal, nothing bool
	nativeZeroInput                       bool
	tokenOperation, meteredZero           bool
	audioDuration                         bool
	outputChars                           int64
	responseBody                          []byte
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

func putCount(counts usage, key string, raw json.RawMessage) {
	var n int64
	if json.Unmarshal(raw, &n) == nil && n > counts[key] {
		counts[key] = n
	}
}

// Audio endpoints may report fractional seconds as a usage quantity or a
// top-level duration. Prefer explicit usage over verbose response metadata.
func audioCounts(root, reported jsonObject, counts usage) usage {
	raw := reported["seconds"]
	if len(reported) == 0 {
		raw = root["duration"]
	}
	value := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		value = strings.TrimSpace(textOf(raw))
	}
	seconds, err := strconv.ParseFloat(value, 64)
	ms := math.Ceil(seconds * 1000)
	if err != nil || math.IsNaN(ms) || ms < 0 || ms >= float64(math.MaxInt64) {
		return counts
	}
	if counts == nil {
		counts = usage{}
	}
	delete(counts, "seconds")
	counts["audio_milliseconds"] = int64(ms)
	return counts
}

func normalize(raw map[string]json.RawMessage) usage {
	if len(raw) == 0 {
		return nil
	}
	out := usage{}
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
	visible, hasVisible := tokenCount(raw["candidatesTokenCount"])
	reasoning, hasReasoning := tokenCount(raw["thoughtsTokenCount"])
	if hasVisible && hasReasoning && visible <= math.MaxInt64-reasoning {
		out["completion_tokens"] = visible + reasoning
	}
	return out
}

func tokenCount(raw json.RawMessage) (int64, bool) {
	var n int64
	valid := len(raw) > 0 && raw[0] != 'n' && json.Unmarshal(raw, &n) == nil && n >= 0
	return n, valid
}

// A single missing or zero component cannot establish that the provider delivered no tokens.
func reportedZeroUsage(reported jsonObject, counts usage, zeroInput bool) bool {
	for name, count := range counts {
		if name != "usage_shape_disjoint" && count > 0 {
			return false
		}
	}
	var output bool
	for name, raw := range reported {
		if count, valid := tokenCount(raw); !valid || count != 0 {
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

func normalizeCacheWrites(raw jsonObject, out usage) {
	if split := objectOf(raw["cache_creation"]); split != nil {
		out["usage_shape_disjoint"] = 1
		if n, ok := tokenCount(split["ephemeral_5m_input_tokens"]); ok {
			out["prompt_cache_write_tokens"] = n
		}
		if n, ok := tokenCount(split["ephemeral_1h_input_tokens"]); ok {
			out["prompt_cache_write_1h_tokens"] = n
		}
	}
	var ordinary, hourly int64
	haveDetails := false
	for _, part := range arrayOf(raw["cacheDetails"]) {
		detail := objectOf(part)
		n, ok := tokenCount(detail["inputTokens"])
		if !ok || n > math.MaxInt32 {
			continue
		}
		switch strings.ToUpper(firstText(jsonText(detail["cacheTtl"]), jsonText(detail["ttl"]))) {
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

// Disconnect estimates use UTF-16 code units for the request and Unicode
// code points for generated output, matching the gateway's billing convention.
func (c *capture) estimate(request []byte) {
	if c.image != nil {
		return
	}
	if c.final {
		return
	}
	var units int64
	for _, char := range string(request) {
		units += int64(utf16.RuneLen(char))
	}
	prompt := (units + 3) / 4
	completion := (c.outputChars + 3) / 4
	c.counts = usage{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion, "usage_estimated": 1}
}

// When a large non-streaming response has no authoritative usage, response
// and request bytes are conservative token upper bounds for budget settlement.
func (c *capture) estimateConservative(request []byte, responseBytes int64) {
	if c.image != nil || c.final {
		return
	}
	prompt := min(int64(len(request)), int64(math.MaxInt32))
	completion := min(max(responseBytes, 0), int64(math.MaxInt32))
	total := min(prompt+completion, int64(math.MaxInt32))
	c.counts = usage{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": total, "usage_estimated": 1}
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

func nonEmptyText(raw json.RawMessage) bool {
	return textOf(raw) != "" || len(arrayOf(raw)) > 0
}

func textLength(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	if raw[0] == '"' {
		return int64(utf8.RuneCountInString(textOf(raw)))
	}
	if raw[0] != '[' {
		return 0
	}
	// Decode a multipart delta once. Re-decoding each nested RawMessage
	// would retain a separate copy of every subtree while estimating usage.
	var parts []any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&parts) != nil {
		return 0
	}
	return partTextLength(parts)
}

func partTextLength(value any) int64 {
	switch node := value.(type) {
	case string:
		return int64(utf8.RuneCountInString(node))
	case []any:
		var count int64
		for _, part := range node {
			if object, ok := part.(map[string]any); ok {
				part = object["text"]
			}
			count += partTextLength(part)
		}
		return count
	default:
		return 0
	}
}

// A role-only prelude and a usage-only event don't start TTFT. Empty tool
// arguments still mark the first token when the tool call itself has arrived.
func (c *capture) output(root jsonObject, typ string) bool {
	content := false
	for _, raw := range arrayOf(root["choices"]) {
		choice := objectOf(raw)
		delta := objectOf(choice["delta"])
		for _, part := range []json.RawMessage{choice["text"], delta["content"], delta["reasoning"], delta["reasoning_content"]} {
			c.outputChars += textLength(part)
			content = content || nonEmptyText(part)
		}
		tools := arrayOf(delta["tool_calls"])
		content = content || len(tools) > 0
		for _, tool := range tools {
			function := objectOf(objectOf(tool)["function"])
			c.outputChars += textLength(function["arguments"])
		}
	}
	delta := root["delta"]
	if strings.HasPrefix(typ, "response.") && strings.HasSuffix(typ, ".delta") {
		c.outputChars += textLength(delta)
	}
	eventType := textOf(root["type"])
	if strings.HasSuffix(eventType, ".delta") && nonEmptyText(delta) {
		content = true
	}
	if typ == "content_block_delta" {
		obj := objectOf(delta)
		for _, field := range []string{"text", "thinking", "partial_json"} {
			c.outputChars += textLength(obj[field])
			if eventType == typ && nonEmptyText(obj[field]) {
				content = true
			}
		}
	}
	return content
}

func (c *capture) event(root, nested jsonObject, typ string) {
	switch typ {
	case "message_stop", "response.completed", "response.incomplete", "response.failed":
		c.terminal = true
	}
	raw := root["error"]
	isError := typ == "error" || typ == "response.failed" || typ == "response.error" || c.eventType == "error" || len(objectOf(raw)) > 0 || nonEmptyText(raw)
	if !isError {
		return
	}
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = nested["error"]
	}
	message := textOf(raw)
	if message == "" {
		message = textOf(objectOf(raw)["message"])
	}
	if message == "" {
		message = textOf(root["message"])
	}
	if message == "" {
		message = "Provider stream reported " + typ
	}
	c.providerError = message
	c.terminal = true
}

func settled(raw jsonObject) bool {
	for _, key := range []string{"prompt_tokens", "input_tokens", "inputTokens", "promptTokens", "promptTokenCount", "total_tokens", "totalTokens", "totalTokenCount"} {
		if _, ok := raw[key]; ok {
			return true
		}
	}
	return false
}

// A zero token report cannot settle an image, search, or other separately measured operation.
func (c *capture) onlyTextUnits() bool {
	if !c.tokenOperation || c.meter == nil {
		return false
	}
	for name, n := range c.meter.counts {
		if n > 0 && name != "billed_requests" && name != "billed_input_characters" && name != "billed_output_characters" {
			return false
		}
	}
	return true
}

func geminiFinished(target jsonObject) bool {
	for _, part := range arrayOf(target["candidates"]) {
		if value := objectOf(part)["finishReason"]; len(value) != 0 && !bytes.Equal(value, []byte("null")) {
			return true
		}
	}
	return false
}

// The response keeps the provider's usage vocabulary. Only the price lookup
// and accounting receive canonical names. Unknown payload fields stay opaque,
// including the floats in a potentially large embedding vector.
func (g *Gateway) observe(ctx context.Context, d deployment, c *capture, raw []byte, t *timing, arrived time.Time) []byte {
	if d.dialect == countMessages {
		c.nothing = true
		return raw
	}
	root := objectOf(bytes.TrimSpace(raw))
	if root == nil {
		return raw
	}
	nested := objectOf(root["response"])
	typ := textOf(root["type"])
	if typ == "" {
		typ = c.eventType
	}
	c.event(root, nested, typ)
	if c.meter != nil && c.providerError == "" {
		target := root
		if nested != nil {
			target = nested
		}
		c.meter.observe(target, c.eventStream, typ)
	}
	if content := c.output(root, typ); content && t.first.IsZero() {
		t.first = arrived
	}
	tier := strings.TrimSpace(textOf(root["service_tier"]))
	if tier == "" {
		tier = strings.TrimSpace(textOf(nested["service_tier"]))
	}
	if tier != "" {
		c.tier = strings.ToLower(tier)
	}
	target := root
	nestedTarget := nested["usage"] != nil || nested["usageMetadata"] != nil || (d.images != nil && c.eventStream && nested != nil)
	if nestedTarget {
		target = nested
	}
	reported := objectOf(target["usage"])
	latest := reported
	gemini := false
	if len(latest) == 0 {
		latest = objectOf(target["usageMetadata"])
		gemini = len(latest) > 0
	}
	settledMetadata := gemini && (!c.eventStream || geminiFinished(target))
	counts := normalize(latest)
	if c.audioDuration {
		counts = audioCounts(root, latest, counts)
	}
	nativeStream := c.eventStream && (d.dialect == fromMessages || d.dialect == nativeMessages)
	if nativeStream && typ == "message_start" {
		startUsage := objectOf(objectOf(root["message"])["usage"])
		c.counts = normalize(startUsage)
		input, present := tokenCount(startUsage["input_tokens"])
		c.nativeZeroInput = present && input == 0
		return raw
	}
	if nativeStream && typ == "message_delta" {
		if c.counts == nil {
			c.counts = usage{}
		}
		for name, count := range counts {
			c.counts[name] = count
		}
		counts = c.counts
	}
	imageEvent := d.images != nil &&
		(target["usage"] != nil || target["data"] != nil || target["output"] != nil || target["tool_usage"] != nil || strings.HasSuffix(typ, ".completed"))
	if imageEvent {
		c.image = d.images.observe(target)
		if c.image != nil {
			counts = c.image.main
			c.final = true
		}
	}
	if len(latest) > 0 && (!gemini || settledMetadata) {
		zero := c.image == nil && reportedZeroUsage(latest, counts, nativeStream && c.nativeZeroInput)
		c.nothing = zero && c.meter == nil
		c.meteredZero = zero && c.onlyTextUnits()
		if typ != "message_start" && (len(counts) != 0 || c.nothing || c.meteredZero) {
			c.final = true
		}
	}
	if len(counts) == 0 && !c.nothing && !c.meteredZero && (!imageEvent || c.image == nil) {
		return raw
	}
	c.counts = counts
	// A failed Responses event still reports work the provider performed.
	// Keep its measured counts for settlement and forward the original usage.
	if d.images != nil && (c.providerError != "" || textOf(target["status"]) == "failed") {
		return raw
	}
	if g.db == nil || (!imageEvent && !settledMetadata && !settled(reported) && !(nativeStream && typ == "message_delta" && len(reported) > 0)) {
		return raw
	}

	billable := usage{}
	for name, n := range counts {
		if strings.TrimSpace(name) != "" && name != "usage_estimated" && name != "provider_delivered_nothing" && n >= 0 {
			billable[name] = n
		}
	}
	c.meter.addTo(billable)
	canonical, _ := json.Marshal(billable)
	var cost sql.NullInt64
	var err error
	if c.nothing {
		cost = sql.NullInt64{Valid: true}
	} else if imageEvent && c.image != nil {
		err = g.db.QueryRowContext(ctx, `SELECT logos_price_image_request($1,$2,$3,nullif($4,''),$5::jsonb,nullif($6::int,0),$7::jsonb)`,
			d.model, d.provider, optionalTime(time.Now()), c.tier, string(canonical), c.image.model, c.image.toolJSON()).Scan(&cost)
	} else {
		err = g.db.QueryRowContext(ctx, `SELECT logos_price_usage($1,$2,$3,nullif($4,''),$5::jsonb)`, d.model, d.provider, optionalTime(time.Now()), c.tier, string(canonical)).Scan(&cost)
	}
	// Price real request or character tariffs first, including when the provider reports zero tokens.
	if err == nil && !cost.Valid && c.meteredZero {
		cost = sql.NullInt64{Valid: true}
	}
	if err != nil || !cost.Valid {
		return raw
	}
	if reported == nil {
		reported = jsonObject{}
	}
	reported["cost"], _ = json.Marshal(float64(cost.Int64) / 1e8)
	reported["cost_currency"] = json.RawMessage(`"USD"`)
	target["usage"], _ = json.Marshal(reported)
	if nestedTarget {
		root["response"], _ = json.Marshal(nested)
	}
	out, err := json.Marshal(root)
	if err != nil {
		return raw
	}
	return out
}
