package protocols

import (
	"encoding/json"
	"fmt"
	"strings"
)

// NormalizeError preserves structured provider details and gives plain errors
// the same public representation for live requests and job polling.
func NormalizeError(code int, body any) (int, any) {
	var detail map[string]any
	var message string
	if obj, ok := body.(map[string]any); ok {
		if nested, ok := obj["error"].(map[string]any); ok {
			if text, ok := nested["message"].(string); ok {
				message = text
				detail = nested
			}
		}
		if detail == nil {
			if text, ok := obj["error"].(string); ok {
				message = text
			} else {
				raw, _ := json.Marshal(obj)
				message = string(raw)
			}
		}
	} else if text, ok := body.(string); ok {
		message = text
	} else if body != nil {
		raw, _ := json.Marshal(body)
		message = string(raw)
	}
	if detail == nil {
		text := []rune(message)
		if len(text) > 500 {
			message = string(text[:497]) + "..."
		}
		if message == "" {
			message = fmt.Sprintf("Upstream returned HTTP %d", code)
		}
		detail = map[string]any{"message": message}
	}
	if _, ok := detail["type"]; !ok {
		kind := "api_error"
		if code >= 400 && code < 500 {
			kind = "invalid_request_error"
		}
		switch code {
		case 401:
			kind = "authentication_error"
		case 403:
			kind = "permission_error"
		case 404:
			kind = "not_found_error"
		case 409:
			kind = "conflict_error"
		case 429:
			kind = "rate_limit_error"
		case 504:
			kind = "timeout_error"
		}
		detail["type"] = kind
	}
	lower := strings.ToLower(message)
	for _, part := range []string{"maximum context length", "exceeds the model's context window", "context length exceeded"} {
		if strings.Contains(lower, part) {
			if _, ok := detail["code"]; !ok {
				detail["code"] = "context_length_exceeded"
			}
			if code >= 500 {
				code = 400
				detail["type"] = "invalid_request_error"
			}
			break
		}
	}
	return code, map[string]any{"error": detail}
}
