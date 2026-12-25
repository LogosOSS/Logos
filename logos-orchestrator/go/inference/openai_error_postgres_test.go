package inference

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"testing"

	"logos.local/orchestrator/worker"
)

func TestLocalChatErrorResponses(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "30")
	f := newRoutingFixture(t)
	const contextBody = `{"error":{"code":"context_length_exceeded","message":"maximum context length is 4096 tokens","type":"invalid_request_error"}}`
	const serverBody = `{"error":{"message":"database error","type":"server_error"}}`
	const limitBody = `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`
	for _, tc := range []struct {
		name            string
		stream          bool
		status          int
		body            string
		want            int
		media, response string
	}{
		{"context", false, 400, contextBody, 400, "application/json", contextBody},
		{"incorrect status", false, 500, `{"error":{"message":"maximum context length is 4096 tokens","type":"server_error"}}`, 400, "application/json", contextBody},
		{"server error", false, 500, serverBody, 500, "application/json", serverBody},
		{"stream", true, 429, limitBody, 200, "text/event-stream", "data: " + limitBody + "\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, mux, response, send := beginLocalRequest(t, f, "chat/completions", tc.stream)
			if tc.stream {
				send(worker.Frame{Type: "stream_start", StatusCode: tc.status, ContentType: "application/json"})
				send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(tc.body))})
				send(worker.Frame{Type: "stream_end", Error: "lane returned HTTP 429"})
			} else {
				raw, err := json.Marshal(laneReply{Status: tc.status, Body: json.RawMessage(tc.body)})
				if err != nil {
					t.Fatal(err)
				}
				send(worker.Frame{Type: "command_result", Success: true, Result: raw})
			}
			res := <-response
			if res == nil {
				t.Fatal("missing response")
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != tc.want || res.Header.Get("Content-Type") != tc.media || string(data) != tc.response {
				t.Errorf("got %d %v %q %v, want %d %s %q", res.StatusCode, res.Header, data, err, tc.want, tc.media, tc.response)
			}
			checkStreamSettlement(t, f, res.Header.Get("X-Request-ID"), "error")
			checkStreamCleanup(t, mux)
		})
	}
}
