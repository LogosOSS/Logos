package main

import (
	"encoding/json"
	"logos.local/gateway/billingcounts"
	"regexp"
	"strconv"
	"strings"
)

// A zero tool model means the authorized image model has no deployment on
// the provider that actually served the chat request.
type imageBilling struct {
	direct          bool
	modelName, size string
	toolModel       int
}

type imageUsage struct {
	model      int
	main, tool usage
}

func isImageOperation(op string) bool {
	switch op {
	case "images/generations", "images/edits", "images/variations":
		return true
	}
	return false
}

func imageToolSize(fields object) string {
	for _, raw := range arrayOf(fields["tools"]) {
		t := objectOf(raw)
		if textOf(t["type"]) == "image_generation" {
			return textOf(t["size"])
		}
	}
	return ""
}

func keepCount(u usage, name string, raw json.RawMessage) {
	var n int64
	if len(raw) != 0 && raw[0] != 'n' && json.Unmarshal(raw, &n) == nil && n >= 0 {
		u[name] = n
	}
}

func imageTokens(reported object) usage {
	u := normalize(reported)
	if u == nil {
		u = usage{}
	}
	keepCount(u, "prompt_tokens", reported["input_tokens"])
	keepCount(u, "completion_tokens", reported["output_tokens"])
	for k, prefix := range billingcounts.DetailGroups() {
		details := objectOf(reported[k])
		for _, name := range []string{"image_tokens", "text_tokens", "cached_tokens"} {
			keepCount(u, prefix+name, details[name])
		}
	}
	cached := objectOf(objectOf(reported["input_tokens_details"])["cached_tokens_details"])
	for _, modality := range []string{"image", "text"} {
		field := modality + "_tokens"
		keepCount(u, "prompt_cache_read_"+field, cached[field])
		keepCount(u, "prompt_cache_read_"+field, cached["cached_"+field])
	}
	return u
}

var deliveredImageSize = regexp.MustCompile(`^([1-9][0-9]{0,4})x([1-9][0-9]{0,4})$`)

func imagePixels(size string) int64 {
	m := deliveredImageSize.FindStringSubmatch(size)
	if m == nil {
		return 0
	}
	w, _ := strconv.ParseInt(m[1], 10, 64)
	h, _ := strconv.ParseInt(m[2], 10, 64)
	return w * h
}

func (b *imageBilling) observe(body object) *imageUsage {
	reported := objectOf(body["usage"])
	size := firstText(textOf(body["size"]), b.size)
	parts := arrayOf(body["data"])
	var counts usage
	if b.direct {
		counts = imageTokens(reported)
		counts["image_generation_request"] = 1
		model := strings.ToLower(b.modelName)
		if (model == "gpt-image-1" || strings.HasPrefix(model, "gpt-image-1.") || strings.HasPrefix(model, "gpt-image-1-")) && objectOf(reported["output_tokens_details"]) == nil {
			keepCount(counts, "completion_image_tokens", reported["output_tokens"])
		}
		if strings.HasSuffix(textOf(body["type"]), ".completed") && textOf(body["b64_json"]) != "" {
			counts["billed_output_images"] = 1
			if area := imagePixels(size); area > 0 {
				counts["billed_output_pixels"] = area
			}
		}
	} else {
		counts = imageTokens(objectOf(objectOf(body["tool_usage"])["image_gen"]))
		parts = arrayOf(body["output"])
	}

	var invoked, missingSize bool
	var count, area int64
	for _, part := range parts {
		item := objectOf(part)
		if b.direct {
			if textOf(item["b64_json"]) == "" && textOf(item["url"]) == "" {
				continue
			}
		} else {
			if textOf(item["type"]) != "image_generation_call" {
				continue
			}
			invoked = true
			if textOf(item["result"]) == "" {
				continue
			}
		}
		count++
		pixels := imagePixels(firstText(textOf(item["size"]), size))
		missingSize = missingSize || pixels == 0
		area += pixels
	}
	if count > 0 {
		counts["billed_output_images"] = count
	}
	if !missingSize && area > 0 {
		counts["billed_output_pixels"] = area
	}
	if b.direct {
		return &imageUsage{main: counts}
	}
	if !invoked {
		for _, n := range counts {
			if n > 0 {
				invoked = true
				break
			}
		}
		if !invoked {
			return nil
		}
	}
	return &imageUsage{model: b.toolModel, main: normalize(reported), tool: counts}
}

func (u *imageUsage) toolJSON() any {
	if u == nil || u.tool == nil {
		return nil
	}
	b, _ := json.Marshal(u.tool)
	return string(b)
}
