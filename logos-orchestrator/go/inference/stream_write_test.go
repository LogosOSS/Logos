package inference

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A write or flush may fail before the HTTP server cancels its request context.
type interruptedWriter struct {
	*httptest.ResponseRecorder
	fail string
}

func (w interruptedWriter) Write(data []byte) (int, error) {
	if w.fail == "body" || w.fail == "schedule" && bytes.HasPrefix(data, []byte(": logos-schedule ")) {
		return 0, io.ErrClosedPipe
	}
	return w.ResponseRecorder.Write(data)
}

func (w interruptedWriter) FlushError() error {
	if w.fail == "flush" {
		return io.ErrClosedPipe
	}
	w.Flush()
	return nil
}

func TestStreamWriteFailureRetainsGeneratedUsage(t *testing.T) {
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"abc🤖d\"}}]}\n\n"
	const measured = "data: {\"usage\":{\"prompt_tokens\":13,\"completion_tokens\":701,\"total_tokens\":714}}\n\n"
	const done = "data: [DONE]\n\n"
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.05")
	for _, tc := range []struct {
		failure, suffix   string
		tokens, estimated int64
	}{
		{"body", "", 2, 1},
		{"schedule", "", 2, 1},
		{"flush", measured, 701, 0},
		{"body", measured + done, 701, 0},
	} {
		t.Run(tc.failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				rec := httptest.NewRecorder()
				var w http.ResponseWriter = interruptedWriter{rec, tc.failure}
				r := httptest.NewRequest("POST", "/", nil)
				tr := tracking{path: "v1/chat/completions", full: true}
				if tc.failure == "schedule" {
					stream, pending := startKeepalive(w, r, tr.path, "req")
					defer stream.close()
					w, r = stream, pending
					time.Sleep(60 * time.Millisecond)
					synctest.Wait()
					w.Header().Set("X-Logos-ETTFT-Ms", "50")
				}
				called := time.Now()
				tr.called = &called
				s := streamResponse{dst: w, usage: &tr}
				err := s.consume([]byte(delta+tc.suffix), 200, "text/event-stream")
				if err == nil || !s.sent || r.Context().Err() != nil {
					t.Fatalf("send %v, sent %t, context %v", err, s.sent, r.Context().Err())
				}
				if tc.failure == "schedule" && rec.Body.String() != keepaliveComment {
					t.Fatalf("unexpected content %q", rec.Body)
				}
				payload := map[string]any{"prompt": "test"}
				err = s.finish(r.Context(), err, payload, true)
				if tr.terminal {
					if err != nil || tr.disconnected {
						t.Fatalf("completed stream: %v, disconnected=%t", err, tr.disconnected)
					}
				} else if err == nil || !tr.disconnected || !strings.Contains(err.Error(), "Client disconnected") {
					t.Fatalf("partial stream: %v, disconnected=%t", err, tr.disconnected)
				}
				tr.addQuantities(payload)
				if tr.counts["completion_tokens"] != tc.tokens || tr.counts["usage_estimated"] != tc.estimated ||
					tr.counts["prompt_tokens"] < 1 || tr.counts["total_tokens"] != tr.counts["prompt_tokens"]+tc.tokens ||
					tr.counts["billed_requests"] != 1 || tr.counts["billed_output_characters"] != 5 || len(tr.response) == 0 {
					t.Fatalf("counts %v, captured=%t", tr.counts, len(tr.response) > 0)
				}
			})
		})
	}
}
