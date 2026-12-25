package inference

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"logos.local/orchestrator/worker"
)

func TestLocalHTTPErrorSettlement(t *testing.T) {
	for _, tc := range []struct {
		name            string
		code            int
		body            any
		message, status string
	}{
		{"structured", 400, map[string]any{"error": map[string]any{"message": "This model's maximum context length is 40960 tokens.", "code": 400}}, "This model's maximum context length is 40960 tokens.", "error"},
		{"plain", 400, "Bad Request: unsupported input", "Bad Request: unsupported input", "error"},
		{"invalid timeout", 400, map[string]any{"error": map[string]string{"message": "invalid timeout value"}}, "invalid timeout value", "error"},
		{"deadline", 504, map[string]any{"error": map[string]string{"message": "engine did not answer in time"}}, "engine did not answer in time", "timeout"},
		{"bounded", 500, map[string]string{"error": "  " + strings.Repeat("β", 501)}, strings.Repeat("β", 497) + "...", "error"},
		{"no message", 503, map[string]string{"other": "private body"}, "", "error"},
		{"blank", 500, map[string]string{"error": "  "}, "", "error"},
		{"context normalized for client", 500, "maximum context length exceeded", "maximum context length exceeded", "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]any{"status_code": tc.code, "body": tc.body})
			if err != nil {
				t.Fatal(err)
			}
			var attempt effortAttempt
			reply, err := attempt.infer(func() (worker.Frame, error) { return worker.Frame{Success: true, Result: raw}, nil })
			if err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("logosnode infer returned HTTP %d", tc.code)
			if tc.message != "" {
				want += ": " + tc.message
			}
			status, reason := reply.failure()
			if status != tc.status || reason != want {
				t.Fatalf("got %s, %q, want %s, %q", status, reason, tc.status, want)
			}
		})
	}
}
