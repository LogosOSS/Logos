package protocols

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"logos.local/orchestrator/identity"
)

// NormalizeError preserves structured provider details and gives plain errors
// the same public representation for live requests and job polling.
func NormalizeError(code int, body any) (int, any) {
	detail, message := providerDetail(body)
	structured := detail != nil
	if !structured {
		if message == "" {
			message = fmt.Sprintf("Upstream returned HTTP %d", code)
		}
		detail = map[string]any{"message": message}
	}
	if _, ok := detail["type"]; !ok {
		detail["type"] = identity.PublicErrorType(code)
	}
	if contextOverflow(message) {
		if _, ok := detail["code"]; !ok {
			detail["code"] = "context_length_exceeded"
		}
		// A raw message has no provider type. Structured 4xx responses keep
		// their type, even when the message mentions a context limit.
		if !structured || code >= 500 {
			detail["type"] = "invalid_request_error"
		}
		if code >= 500 {
			code = 400
		}
	}
	return code, map[string]any{"error": detail}
}

// Copy a structured error before adding defaults. Keep unstructured messages
// bounded since they can contain an entire upstream response.
func providerDetail(body any) (map[string]any, string) {
	if obj, ok := body.(map[string]any); ok {
		if nested, ok := obj["error"].(map[string]any); ok {
			if message, ok := nested["message"].(string); ok {
				return maps.Clone(nested), message
			}
		}
		if message, ok := obj["error"].(string); ok {
			body = message
		}
	}
	var message string
	switch value := body.(type) {
	case nil:
		return nil, ""
	case string:
		message = value
	case []byte:
		// Replace invalid UTF-8 bytes instead of JSON-encoding them as base64.
		message = string([]rune(string(value)))
	default:
		raw, _ := json.Marshal(value)
		message = string(raw)
	}
	if len(message) > 500 {
		if text := []rune(message); len(text) > 500 {
			message = string(text[:497]) + "..."
		}
	}
	return nil, message
}

func contextOverflow(message string) bool {
	lower := strings.ToLower(message)
	return strings.Contains(lower, "maximum context length") ||
		strings.Contains(lower, "exceeds the model's context window") ||
		strings.Contains(lower, "context length exceeded")
}
