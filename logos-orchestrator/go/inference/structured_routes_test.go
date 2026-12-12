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

func TestMessagesSearchRequiresKeyBeforeDelegating(t *testing.T) {
	const payload = `{"model":"fixture","messages":[{"role":"user","content":"query"}],"tools":[{"type":"web_search_20250305","name":"web_search"}],"stream":true}`
	calls := 0
	a := API{Auth: &identity.Public{Store: nativeTestKeys{}}, Gateway: &gatewayclient.Proxy{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		b, err := io.ReadAll(r.Body)
		if string(b) != payload || err != nil || r.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Error("lost message or credentials", err)
		}
		w.WriteHeader(200)
	})}}
	mux := http.NewServeMux()
	a.Routes(mux)
	for _, auth := range []bool{false, true} {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(payload))
		if auth {
			r.Header.Set("Authorization", "Bearer fixture-key")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if !auth && (w.Code != 401 || calls != 0) || auth && (w.Code != 200 || calls != 1) {
			t.Fatal(auth, w.Code, calls)
		}
	}
}

func TestImageGenerationToolsRequireTheirOwnModelGrant(t *testing.T) {
	grants := []deployment{{name: "fixture-image", aliases: []string{"fixture-alias"}}, {name: "gpt-image-1"}}
	for _, tc := range []struct {
		models []string
		denied bool
	}{
		{[]string{""}, false}, {[]string{"fixture-alias"}, false}, {[]string{"unknown"}, true}, {[]string{"fixture-image", "fixture-image"}, false}, {[]string{"fixture-image", "different"}, true},
	} {
		var tools []any
		for _, model := range tc.models {
			tools = append(tools, map[string]any{"type": "image_generation", "model": model})
		}
		if err := checkImageTools(map[string]any{"tools": tools}, grants); (err != nil) != tc.denied || err != nil && err.code != 403 {
			t.Fatal(tc, err)
		}
	}
}
