package main

import (
	"encoding/base64"
	"encoding/json"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// These are the non-token quantities the scheduler priced when it forwarded a cloud request.
type operationMeter struct {
	counts                    usage
	searchSuffix              string
	annotations, maps, speech bool
	durationKey               string
	streamChars               int64
}

func meteredOperation(op string, r *http.Request, d deployment) bool {
	switch op {
	case "", "messages/count_tokens", "images/generations", "images/edits", "images/variations":
		return false
	case "chat/completions", "completions", "embeddings", "responses", "audio/speech", "audio/transcriptions", "audio/translations":
		for _, header := range []string{"Policy", "Logos-Context", "Logos_context"} {
			if len(r.Header.Values(header)) > 0 {
				return true
			}
		}
		ctx := r.Context()
		return d.schedulerPricing || ctx.Value(cloudJobKey{}) != nil || ctx.Value(batchPriorityKey{}) != nil ||
			strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/")
	default:
		return true
	}
}

func newOperationMeter(op string, fields object) *operationMeter {
	m := &operationMeter{
		counts:      usage{"billed_requests": 1},
		annotations: len(fields["document_annotation_format"]) > 0 && string(fields["document_annotation_format"]) != "null",
		speech:      op == "audio/speech",
	}
	m.content(fields["input"])
	m.counts["billed_input_characters"] += batchTextSize(fields["prompt"])
	for _, raw := range arrayOf(fields["messages"]) {
		m.content(objectOf(raw)["content"])
	}
	for _, threshold := range []struct {
		name string
		min  int64
	}{{"billed_input_video_milliseconds_above_8s", 8000}, {"billed_input_video_milliseconds_above_15s", 15000}} {
		if ms := m.counts["billed_input_video_milliseconds"]; ms > threshold.min {
			m.counts[threshold.name] = ms
		}
	}
	m.selectTools(fields)
	if m.speech {
		m.durationKey = "billed_output_milliseconds"
		res := strings.ToLower(firstText(textOf(fields["resolution"]), textOf(fields["size"])))
		if strings.Contains(res, "4k") {
			m.durationKey += "_4k"
		} else if strings.Contains(res, "1080") {
			m.durationKey += "_1080p"
		}
		m.counts[m.durationKey] = milliseconds(fields["duration"], fields["seconds"])
	}
	return m
}

func (m *operationMeter) selectTools(fields object) {
	size := textOf(fields["search_context_size"])
	foundSearch := false
	for _, raw := range arrayOf(fields["tools"]) {
		tool := objectOf(raw)
		switch textOf(tool["type"]) {
		case "google_maps", "maps", "googleMaps":
			m.maps = true
		case "web_search", "web_search_preview":
			level := textOf(tool["search_context_size"])
			if !foundSearch && (level == "low" || level == "medium" || level == "high") {
				size = level
				foundSearch = true
			}
		}
	}
	if size == "low" || size == "high" {
		m.searchSuffix = "_" + size
	}
}

func milliseconds(values ...json.RawMessage) int64 {
	for _, raw := range values {
		if len(raw) == 0 {
			continue
		}
		n, err := strconv.ParseFloat(jsonText(raw), 64)
		if err == nil && n >= 0 && n <= float64(math.MaxInt32)/1000 {
			return int64(math.Ceil(n * 1000))
		}
		return 0
	}
	return 0
}

func knownPixels(w, h int64) int64 {
	if w <= 0 || h <= 0 || w > math.MaxInt32/h {
		return 0
	}
	return w * h
}

var inputImageSize = regexp.MustCompile(`^([0-9]+)\s*[xX]\s*([0-9]+)$`)

func mediaPixels(p object) int64 {
	var w, h int64
	if json.Unmarshal(p["width"], &w) == nil && json.Unmarshal(p["height"], &h) == nil && w > 0 && h > 0 {
		return knownPixels(w, h)
	}
	size := strings.TrimSpace(textOf(p["size"]))
	if v := inputImageSize.FindStringSubmatch(size); v != nil {
		w, _ = strconv.ParseInt(v[1], 10, 32)
		h, _ = strconv.ParseInt(v[2], 10, 32)
		return knownPixels(w, h)
	}
	for _, key := range []string{"image_url", "image", "source"} {
		if pixels := embeddedPixels(p[key]); pixels > 0 {
			return pixels
		}
	}
	return 0
}

func embeddedPixels(part json.RawMessage) int64 {
	value := textOf(part)
	if nested := objectOf(part); nested != nil {
		value = firstText(textOf(nested["url"]), textOf(nested["data"]), textOf(nested["base64"]))
	}
	if strings.HasPrefix(value, "data:") {
		_, value, _ = strings.Cut(value, ",")
	}
	if value == "" || len(value) > (32<<20)*4/3+8 || strings.HasPrefix(value, "https://") || strings.HasPrefix(value, "http://") {
		return 0
	}
	src := base64.NewDecoder(base64.StdEncoding, strings.NewReader(value))
	if config, _, err := image.DecodeConfig(io.LimitReader(src, 32<<20)); err == nil {
		return knownPixels(int64(config.Width), int64(config.Height))
	}
	return 0
}

func (m *operationMeter) content(raw json.RawMessage) {
	m.counts["billed_input_characters"] += batchTextSize(raw)
	// Walk nested input parts iteratively. A provider URL is never fetched for metering.
	parts := arrayOf(raw)
	for len(parts) > 0 {
		part := objectOf(parts[len(parts)-1])
		parts = parts[:len(parts)-1]
		switch textOf(part["type"]) {
		case "image", "input_image", "image_url":
			m.counts["billed_input_images"]++
			m.counts["billed_input_pixels"] += mediaPixels(part)
		case "video", "input_video", "video_url":
			m.counts["billed_input_video_milliseconds"] += milliseconds(part["duration"], part["duration_seconds"], part["durationSeconds"])
		}
		parts = append(parts, arrayOf(part["content"])...)
	}
}

func (m *operationMeter) observe(body object, stream bool, typ string) {
	output := batchUsage(body)
	for k, n := range output {
		if !strings.HasPrefix(k, "billed_") || n <= 0 {
			continue
		}
		switch k {
		case "billed_search_queries", "billed_search_prompts":
			k += m.searchSuffix
		case "billed_ocr_pages":
			if m.annotations {
				m.counts["billed_annotation_pages"] = n
			}
		case "billed_output_characters":
			if stream && len(body["choices"]) > 0 {
				m.streamChars += n
			}
		}
		m.counts[k] = max(m.counts[k], n)
	}
	if stream {
		switch typ {
		case "response.output_text.delta":
			m.streamChars += textLength(body["delta"])
		case "content_block_delta":
			m.streamChars += textLength(objectOf(body["delta"])["text"])
		}
		m.counts["billed_output_characters"] = max(m.counts["billed_output_characters"], m.streamChars)
	}
	if m.maps {
		var n int64
		for _, c := range arrayOf(body["candidates"]) {
			n += int64(len(arrayOf(objectOf(objectOf(c)["groundingMetadata"])["webSearchQueries"])))
		}
		if n > 0 {
			m.counts["billed_google_maps_queries"] = n
		}
	}
	if m.speech && len(body["duration"]) > 0 {
		m.counts[m.durationKey] = milliseconds(body["duration"])
	}
}

func (m *operationMeter) addTo(counts usage) {
	if m == nil {
		return
	}
	for k, n := range m.counts {
		if n > 0 && n <= math.MaxInt32 {
			counts[k] = n
		}
	}
}
