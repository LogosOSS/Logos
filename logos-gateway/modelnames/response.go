package modelnames

import (
	"slices"
	"strconv"
	"time"
)

func OpenAI(id string, minimum, current, overall int, start time.Time) map[string]any {
	out := map[string]any{"id": id, "object": "model", "created": start.Unix(), "owned_by": "logos"}
	if minimum > 0 {
		out["max_model_len"] = minimum
		out["max_model_len_current_min"] = minimum
	}
	if current > 0 {
		out["max_model_len_current_max"] = current
	}
	if overall > 0 {
		out["max_model_len_overall"] = overall
	}
	return out
}
func Anthropic(id, name, description string, minimum, overall int, start time.Time) map[string]any {
	display := description
	if display == "" {
		display = name
	}
	var window any
	if minimum > 0 {
		window = minimum
	} else if overall > 0 {
		window = overall
	}
	return map[string]any{"type": "model", "id": id, "display_name": display, "created_at": start.Format(time.RFC3339), "max_input_tokens": window, "max_tokens": nil, "capabilities": nil, "allowed_fallback_models": nil}
}

// Page uses the visible model ID as its cursor. Each endpoint normalizes its own query values.
func Page(data []map[string]any, after, limit string) map[string]any {
	if after != "" {
		if i := slices.IndexFunc(data, func(m map[string]any) bool { return m["id"] == after }); i >= 0 {
			data = data[i+1:]
		}
	}
	total := len(data)
	if n, err := strconv.Atoi(limit); err == nil {
		data = data[:min(len(data), max(1, min(n, 1000)))]
	}
	var first, last any
	if len(data) > 0 {
		first, last = data[0]["id"], data[len(data)-1]["id"]
	}
	return map[string]any{"data": data, "first_id": first, "last_id": last, "has_more": len(data) < total}
}
