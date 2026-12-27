package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLocalProxyPreservesErrorResponses(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		status               int
		media, request, body string
	}{
		{"context", 400, "application/json", `{"messages":[]}`, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long"}}`},
		{"provider", 500, "application/json", `{"messages":[]}`, `{"error":{"type":"server_error","message":"database error"}}`},
		{"stream", 200, "text/event-stream", `{"stream":true,"messages":[]}`, "data: " + `{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}` + "\n\ndata: [DONE]\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, err := orchestratorProxy("http://orchestrator.test")
			if err != nil {
				t.Fatal(err)
			}
			proxy.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.media}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
			})
			g := Gateway{local: proxy}
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(tc.request))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			g.serveModel(w, req, gatewayKey{}, admissionPolicy{}, []byte(tc.request), time.Now())
			if w.Code != tc.status || w.Header().Get("Content-Type") != tc.media || w.Body.String() != tc.body || g.localRequests.Load() != 1 {
				t.Fatalf("got %d %v %q, want %d %s %q", w.Code, w.Header(), w.Body, tc.status, tc.media, tc.body)
			}
		})
	}
}
