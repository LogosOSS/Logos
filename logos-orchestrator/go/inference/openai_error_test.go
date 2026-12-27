package inference

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

func TestChatRequestErrors(t *testing.T) {
	api := API{Auth: &identity.Public{Store: nativeTestKeys{}}}
	mux := http.NewServeMux()
	api.Routes(mux)
	for _, tc := range []struct {
		name, payload string
		authenticated bool
		status        int
		kind          string
	}{
		{"malformed JSON", "{invalid json}", true, 400, "invalid_request_error"},
		{"missing key", `{"messages":[{"role":"user","content":"hi"}]}`, false, 401, "authentication_error"},
		{"array", `["not","an","object"]`, true, 400, "invalid_request_error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.payload))
			req.Header.Set("Content-Type", "application/json")
			if tc.authenticated {
				req.Header.Set("logos_key", "fixture-key")
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			var body map[string]any
			if w.Code != tc.status || w.Header().Get("Content-Type") != "application/json" || json.Unmarshal(w.Body.Bytes(), &body) != nil {
				t.Fatalf("invalid response %d %v %q", w.Code, w.Header(), w.Body)
			}
			detail, _ := body["error"].(map[string]any)
			message, _ := detail["message"].(string)
			if len(body) != 1 || message == "" || detail["type"] != tc.kind {
				t.Fatalf("unexpected error %v", body)
			}
		})
	}
}

func TestUpstreamMessage(t *testing.T) {
	for _, tc := range []struct {
		body any
		want string
	}{
		{map[string]any{"error": map[string]any{"message": "prompt too long", "type": "BadRequestError"}}, "prompt too long"},
		{map[string]any{"error": " lane offline "}, "lane offline"},
		{"Internal Server Error\n", "Internal Server Error"},
		{strings.Repeat("β", 600), strings.Repeat("β", 497) + "..."},
		{nil, ""}, {" ", ""}, {[]byte("bytes"), ""}, {map[string]any{}, ""}, {map[string]any{"error": ""}, ""},
		{map[string]any{"error": map[string]any{"type": "x"}}, ""}, {map[string]any{"response": "x"}, ""},
	} {
		if got := upstreamMessage(tc.body); got != tc.want {
			t.Errorf("%v gave %q, want %q", tc.body, got, tc.want)
		}
	}
}

func TestWorkerErrorResponse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		provider string
		want     int
		detail   string
	}{
		{"context", 400, `{"message":"maximum context length is 4096 tokens, got 8000","type":"invalid_request_error","code":"context_length_exceeded"}`, 400, `{"message":"maximum context length is 4096 tokens, got 8000","type":"invalid_request_error","code":"context_length_exceeded"}`},
		{"incorrect status", 500, `{"message":"maximum context length is 8192 tokens, but got 10000","type":"server_error"}`, 400, `{"message":"maximum context length is 8192 tokens, but got 10000","type":"invalid_request_error","code":"context_length_exceeded"}`},
		{"server error", 500, `{"message":"database error","type":"server_error"}`, 500, `{"message":"database error","type":"server_error"}`},
		{"code and param", 400, `{"message":"context too long","code":"context_length_exceeded","param":"messages"}`, 400, `{"message":"context too long","type":"invalid_request_error","code":"context_length_exceeded","param":"messages"}`},
		{"not found", 404, `{"message":"Not found","code":"model_not_found"}`, 404, `{"message":"Not found","type":"not_found_error","code":"model_not_found"}`},
		{"invalid model", 422, `{"message":"Invalid param","code":"invalid_model","param":"model"}`, 422, `{"message":"Invalid param","type":"invalid_request_error","code":"invalid_model","param":"model"}`},
		{"custom type", 400, `{"message":"custom","type":"my_error_type"}`, 400, `{"message":"custom","type":"my_error_type"}`},
		{"explicit success type", 200, `{"message":"ok","type":"custom_type"}`, 200, `{"message":"ok","type":"custom_type"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(laneReply{Status: tc.status, Body: json.RawMessage(`{"error":` + tc.provider + `}`)})
			if err != nil {
				t.Fatal(err)
			}
			reply, err := (&effortAttempt{}).infer(func() (worker.Frame, error) { return worker.Frame{Success: true, Result: raw}, nil })
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			reply.writeResponse(w)
			var got, want map[string]any
			if err := json.Unmarshal([]byte(`{"error":`+tc.detail+`}`), &want); err != nil {
				t.Fatal(err)
			}
			if w.Code != tc.want || w.Header().Get("Content-Type") != "application/json" || json.Unmarshal(w.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %d %v %q, want %d %v", w.Code, w.Header(), w.Body, tc.want, want)
			}
		})
	}
}

func TestProviderErrorBeforeFirstStreamEvent(t *testing.T) {
	const body = `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}`
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "1")
	for _, tc := range []struct {
		name         string
		late, chunks bool
	}{
		{"before keepalive", false, true},
		{"after keepalive", true, true},
		{"terminal error", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := httptest.NewRecorder()
				request := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				stream, _ := startKeepalive(w, request, "v1/chat/completions", "fixture")
				defer stream.close()
				stream.Header().Set("X-Request-ID", "fixture")
				prefix := ""
				if tc.late {
					time.Sleep(1100 * time.Millisecond)
					synctest.Wait()
					prefix = keepaliveComment
				}
				var attempt effortAttempt
				err := attempt.stream(func(sink streamConsumer) error {
					if !tc.chunks {
						return &worker.StreamError{Status: 429, Body: json.RawMessage(body)}
					}
					if err := sink([]byte(body[:8]), 429, "application/json"); err != nil {
						return err
					}
					return sink([]byte(body[8:]), 429, "application/json")
				}, func([]byte, int, string) error { t.Fatal("forwarded error as content"); return nil })
				var failure *worker.StreamError
				if !errors.As(err, &failure) || failure.Status != 429 {
					t.Fatal(err)
				}
				result := laneReply{Status: failure.Status, Body: failure.Body}
				result.normalizeFailure()
				result.writeResponse(stream)
				want := prefix + "data: " + body + "\n\ndata: [DONE]\n\n"
				if w.Code != 200 || w.Header().Get("Content-Type") != "text/event-stream" || w.Header().Get("X-Request-ID") != "fixture" || w.Body.String() != want {
					t.Fatalf("got %d %v %q, want SSE %q", w.Code, w.Header(), w.Body, want)
				}
			})
		})
	}
}

func TestWorkerFailureBeforeKeepaliveRetainsStatus(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "30")
	for _, tc := range []struct {
		status int
		body   string
	}{{429, `{"detail":"capacity"}`}, {504, ""}} {
		w := httptest.NewRecorder()
		stream, _ := startKeepalive(w, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil), "v1/chat/completions", "fixture")
		reply := laneReply{Status: tc.status, Body: json.RawMessage(tc.body)}
		reply.normalizeFailure()
		reply.writeResponse(stream)
		stream.close()
		if w.Code != tc.status || w.Header().Get("Content-Type") != "application/json" || !json.Valid(w.Body.Bytes()) {
			t.Fatalf("got %d %v %q for worker status %d", w.Code, w.Header(), w.Body, tc.status)
		}
	}
}
