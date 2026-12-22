package inference

import (
	"logos.local/gateway/credentials"
	"logos.local/orchestrator/gatewayclient"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEffortAdaptationOnlyAfterAutomaticSelection(t *testing.T) {
	const secret = "synthetic"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Logos-Provider") != "7" {
			t.Error("selection lost provider pin")
		}
		if credentials.Selected(r.Header.Get(credentials.SelectionHeader), 2, "example", secret) {
			w.WriteHeader(200)
			return
		}
		w.WriteHeader(204)
	}))
	defer server.Close()
	proxy, err := gatewayclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	api := API{Gateway: proxy}
	for _, tc := range []struct {
		requested string
		want      int
	}{{"", 200}, {"logos-v1", 200}, {"example", 204}, {"alias", 204}} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		r.Header.Set(credentials.SelectionHeader, "untrusted")
		api.forwardCloud(w, r, 2, map[string]any{"reasoning_effort": "high"}, nil, tc.requested, deployment{name: "example", provider: 7, pinCloud: true})
		if w.Code != tc.want {
			t.Errorf("requested %q: %d want %d", tc.requested, w.Code, tc.want)
		}
	}
}
