package protocols

import (
	"maps"
	"reflect"
	"strings"
	"testing"
)

func TestProviderErrorEnvelope(t *testing.T) {
	const contextCode = "context_length_exceeded"
	for _, tc := range []struct {
		name                string
		status              int
		input               any
		want                int
		message, kind, code string
	}{
		{"plain", 503, "Service unavailable", 503, "Service unavailable", "api_error", ""},
		{"string field", 500, map[string]any{"error": "internal failure"}, 500, "internal failure", "api_error", ""},
		{"bytes", 500, []byte("some error bytes"), 500, "some error bytes", "api_error", ""},
		{"malformed UTF-8", 502, []byte("bad\xffinput"), 502, "bad�input", "api_error", ""},
		{"missing", 500, nil, 500, "Upstream returned HTTP 500", "api_error", ""},
		{"empty", 500, "", 500, "Upstream returned HTTP 500", "api_error", ""},
		{"unrelated", 500, "some unrelated error", 500, "some unrelated error", "api_error", ""},
		{"limit", 500, strings.Repeat("β", 500), 500, strings.Repeat("β", 500), "api_error", ""},
		{"long", 500, strings.Repeat("β", 1000), 500, strings.Repeat("β", 497) + "...", "api_error", ""},
		{"maximum", 500, "This model's maximum context length is 4096 tokens.", 400, "This model's maximum context length is 4096 tokens.", "invalid_request_error", contextCode},
		{"exceeds", 500, "Input exceeds model's maximum context length of 8192 tokens", 400, "Input exceeds model's maximum context length of 8192 tokens", "invalid_request_error", contextCode},
		{"substring", 500, "context length exceeded", 400, "context length exceeded", "invalid_request_error", contextCode},
		{"case", 500, "MAXIMUM CONTEXT LENGTH is 4096", 400, "MAXIMUM CONTEXT LENGTH is 4096", "invalid_request_error", contextCode},
		{"client error", 400, "maximum context length exceeded", 400, "maximum context length exceeded", "invalid_request_error", contextCode},
		{"inferred type", 429, "exceeds the model's context window", 429, "exceeds the model's context window", "invalid_request_error", contextCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, got := NormalizeError(tc.status, tc.input)
			detail := map[string]any{"message": tc.message, "type": tc.kind}
			if tc.code != "" {
				detail["code"] = tc.code
			}
			if status != tc.want || !reflect.DeepEqual(got, map[string]any{"error": detail}) {
				t.Fatalf("got %d %#v, want %d %#v", status, got, tc.want, detail)
			}
		})
	}
}

func TestStructuredProviderError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		input      map[string]any
		want       int
		kind, code string
	}{
		{"complete", 400, map[string]any{"message": "bad input", "type": "invalid_request_error", "code": "model_not_found"}, 400, "invalid_request_error", "model_not_found"},
		{"provider fields", 429, map[string]any{"message": "rate limit", "type": "rate_limit_error", "param": nil}, 429, "rate_limit_error", ""},
		{"missing type", 400, map[string]any{"message": "bad input"}, 400, "invalid_request_error", ""},
		{"client type", 429, map[string]any{"message": "maximum context length"}, 429, "rate_limit_error", "context_length_exceeded"},
		{"context", 500, map[string]any{"message": "maximum context length is 4096 tokens, got 8000", "type": "server_error"}, 400, "invalid_request_error", "context_length_exceeded"},
		{"provider code", 502, map[string]any{"message": "context length exceeded", "code": "custom_limit", "param": "messages"}, 400, "invalid_request_error", "custom_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := maps.Clone(tc.input)
			status, got := NormalizeError(tc.status, map[string]any{"error": tc.input})
			if !maps.Equal(tc.input, original) {
				t.Errorf("changed provider record from %v to %v", original, tc.input)
			}
			original["type"] = tc.kind
			if tc.code != "" {
				original["code"] = tc.code
			}
			if status != tc.want || !reflect.DeepEqual(got, map[string]any{"error": original}) {
				t.Fatalf("got %d %#v, want %d %#v", status, got, tc.want, original)
			}
		})
	}
}
