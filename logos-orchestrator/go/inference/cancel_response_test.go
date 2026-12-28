package inference

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/worker"
)

type cancelledBody struct{ stop context.CancelFunc }

func (b cancelledBody) Read([]byte) (int, error) {
	b.stop()
	return 0, io.ErrUnexpectedEOF
}

func TestCancelledBodyReadDoesNotReportOversize(t *testing.T) {
	mux := http.NewServeMux()
	live := &monitoring.Live{Secret: "fixture"}
	api := API{Auth: &identity.Public{Store: nativeTestKeys{}}}
	api.Routes(mux)
	live.Routes(mux)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", cancelledBody{cancel})
	req.Header.Set("Authorization", "Bearer fixture-key")
	req.Header.Set("X-Logos-Client-Tag", "fixture")
	out := httptest.NewRecorder()
	live.Tagged(mux).ServeHTTP(out, req)
	if out.Code != 499 || !strings.Contains(out.Body.String(), "Client closed request") {
		t.Fatalf("status %d: %s", out.Code, out.Body)
	}
	checkStreamCleanup(t, mux)
}

func TestNoUsageForUndispatchedStream(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	tr := tracking{path: "v1/chat/completions"}
	s := streamResponse{usage: &tr}
	err := s.streamWithRetry(ctx, &worker.WarmLease{}, "fixture", 0, nil, time.Minute, &effortAttempt{})
	err = s.finish(ctx, err, map[string]any{"prompt": "test"}, true)
	if !errors.Is(err, context.Canceled) || tr.called != nil || tr.returned != nil || tr.disconnected || len(tr.counts) > 0 {
		t.Fatalf("err=%v disconnected=%t usage=%v", err, tr.disconnected, tr.counts)
	}
}

func TestDisconnectBeforeLastEventDelimiter(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		path, final      string
		tokens, estimate int64
	}{
		{"v1/chat/completions", `data: {"usage":{"prompt_tokens":7,"completion_tokens":37}}`, 37, 0},
		{"v1/messages", `data: {"type":"message_delta","usage":{"output_tokens":29}}` + "\n", 29, 0},
		{"v1/chat/completions", `data: {"choices":[{"delta":{"content":"hello"}}]}` + "\n" + `data: {"usage":`, 2, 1},
	} {
		started := time.Now()
		tr := tracking{path: tc.path, observation: observation{called: &started}}
		if err := tr.feed([]byte(tc.final)); err != nil {
			t.Fatal(err)
		}
		reply := streamResponse{usage: &tr}
		err := reply.finish(ctx, context.Canceled, map[string]any{"prompt": "test"}, true)
		if err == nil || !tr.disconnected || tr.counts["completion_tokens"] != tc.tokens || tr.counts["usage_estimated"] != tc.estimate {
			t.Errorf("%s: err=%v disconnected=%t usage=%v", tc.path, err, tr.disconnected, tr.counts)
		}
	}
}

func TestStreamWriterWithoutFlusher(t *testing.T) {
	out := httptest.NewRecorder()
	reply := streamResponse{dst: struct{ http.ResponseWriter }{out}}
	if err := reply.send([]byte("event"), "text/event-stream"); err != nil || out.Body.String() != "event" {
		t.Fatal(out.Body, err)
	}
}
