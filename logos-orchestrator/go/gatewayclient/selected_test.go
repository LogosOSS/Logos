package gatewayclient

import (
	"logos.local/gateway/credentials"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSelectedRequestMarker(t *testing.T) {
	const secret = "synthetic"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tags := r.Header.Values(credentials.SelectionHeader)
		if len(tags) == 0 {
			w.WriteHeader(204)
			return
		}
		if len(tags) != 1 || !credentials.Selected(tags[0], 3, "example", secret) || credentials.Selected(tags[0], 3, "other", secret) || credentials.Selected(tags[0], 1, "example", secret) {
			w.WriteHeader(400)
			return
		}
		w.WriteHeader(200)
	}))
	defer s.Close()
	proxy, err := New(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{204, 200, 204} {
		if i == 2 {
			t.Setenv("LOGOS_INTERNAL_SECRET", "")
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		req.Header.Add(credentials.SelectionHeader, "untrusted")
		w := httptest.NewRecorder()
		if i == 0 {
			proxy.ServeHTTP(w, req)
		} else {
			proxy.ServeSelected(w, req, 3, "example")
		}
		if w.Code != want {
			t.Errorf("case %d status %d, want %d", i, w.Code, want)
		}
	}
}
