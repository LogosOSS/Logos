package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNamedWorkerHandoffAndAutomaticSelection(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/jobs/v1/chat/completions"} {
		for _, named := range []bool{true, false} {
			t.Run(path, func(t *testing.T) {
				proxy, err := orchestratorProxy("http://scheduler.test")
				if err != nil {
					t.Fatal(err)
				}
				proxy.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					pin := ""
					if named {
						pin = "501/503"
					}
					if got := req.Header.Get(localDeploymentHeader); got != pin {
						t.Fatalf("selected worker %q, want %q", got, pin)
					}
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})
				g := &Gateway{local: proxy}
				req := httptest.NewRequest("POST", path, nil)
				req.Header.Set(localDeploymentHeader, "999/1")
				req.Header.Set("Connection", localDeploymentHeader)
				w := httptest.NewRecorder()
				if named {
					g.proxySelectedLocal(w, req, deployment{model: 501, provider: 503})
				} else {
					g.proxyLocal(w, req)
				}
				if w.Code != 200 {
					t.Fatalf("status %d", w.Code)
				}
			})
		}
	}
}
