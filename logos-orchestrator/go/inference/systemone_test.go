package inference

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"logos.local/orchestrator/identity"
)

func TestDecisionRouteRejectsInvalidQuestionsBeforeAnyPaidCompletion(t *testing.T) {
	api := API{Auth: &identity.Public{Store: nativeTestKeys{}}}
	mux := http.NewServeMux()
	api.Routes(mux)
	for _, tc := range []struct {
		key  string
		want int
	}{{"", 401}, {"fixture-key", 422}} {
		req := httptest.NewRequest("POST", "/v1/systemone", strings.NewReader(`{"model":"autotrust/JEV-27B-VL","state":"ticket","questions":{"late":{"type":"choice","criteria":{"one":null}}}}`))
		if tc.key != "" {
			req.Header.Set("Authorization", "Bearer "+tc.key)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	for _, s := range []string{"catalogued-model", "another-model"} {
		req := httptest.NewRequest("POST", "/v1/completions", nil)
		req.Header.Set("X-Logos-Model-Override", "jev-decision")
		if out := laneModel(req.Context(), s); out != s {
			t.Fatal(out)
		}
		if out := laneModel(context.WithValue(req.Context(), decisionAdapterKey{}, true), s); out != "jev-decision" {
			t.Fatal(out)
		}
	}
}
