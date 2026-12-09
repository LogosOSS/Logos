package inference

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

func TestWebSearchAuthenticatesBeforeDelegatingToItsGateway(t *testing.T) {
	calls := 0
	proxy := &gatewayclient.Proxy{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if r.Method != "POST" || r.URL.Path != "/v1/web-search" || r.Header.Get("Authorization") != "Bearer fixture-key" || err != nil || string(body) != `{"query":"terms"}` {
			t.Fatal(r.URL, err, string(body))
		}
		calls++
		w.WriteHeader(200)
	})}
	a := API{Auth: &identity.Public{Store: nativeTestKeys{}}, Gateway: proxy}
	mux := http.NewServeMux()
	a.Routes(mux)
	service := protocols.CanonicalPublicPaths(mux)
	for _, c := range []struct {
		path, key string
		code      int
	}{{"/v1/web-search", "", 401}, {"/v1/web-search", "fixture-key", 200}, {"/v1/%77eb-search", "fixture-key", 404}, {"/openai/web-search", "fixture-key", 404}} {
		req := httptest.NewRequest("POST", c.path, strings.NewReader(`{"query":"terms"}`))
		if c.key != "" {
			req.Header.Set("Authorization", "Bearer "+c.key)
		}
		w := httptest.NewRecorder()
		service.ServeHTTP(w, req)
		if w.Code != c.code {
			t.Error(c.path, w.Code, w.Body.String())
		}
	}
	if calls != 1 {
		t.Fatal(calls)
	}
}
