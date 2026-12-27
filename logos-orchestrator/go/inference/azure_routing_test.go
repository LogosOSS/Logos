package inference

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/worker"
)

func TestAutomaticSelectionSkipsExhaustedAzureDeployment(t *testing.T) {
	f := newRoutingFixture(t)
	f.exec("UPDATE providers SET provider_type='cloud',cloud_provider_type='azure' WHERE id=$1", f.provider)
	f.exec("UPDATE model_provider SET endpoint='/deployments/blue/chat' WHERE provider_id=$1", f.provider)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Logos-Provider") != fmt.Sprint(f.provider) {
			t.Error("lost provider pin")
		}
		w.Header().Set("X-RateLimit-Remaining-Tokens", "0")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	proxy, err := gatewayclient.New(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	api := API{Gateway: proxy, DB: f.db, Candidates: f.candidates, Workers: worker.NewRegistry(time.Minute)}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"test"}]}`, f.name)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Logos-Provider", fmt.Sprint(f.provider))
	out := httptest.NewRecorder()
	api.execute(out, req, "v1/chat/completions", f.key, time.Now(), false)
	if out.Code != 200 || !out.Flushed || out.Body.String() != "data: [DONE]\n\n" {
		t.Fatalf("stream response %d: %s", out.Code, out.Body)
	}
	choose := func() deployment {
		t.Helper()
		all, fault := allowedDeployments(t.Context(), f.candidates, f.key.ID)
		if fault != nil || len(all) != 1 {
			t.Fatal(all, fault)
		}
		return api.bestReadyModel(all, []classification.Candidate{{ModelID: int64(f.model), Weight: 1}}, policy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", cost: -1024}, nil)
	}
	if chosen := choose(); chosen.provider != 0 {
		t.Fatal("automatic selection reused the exhausted deployment")
	}
	f.exec("UPDATE model_provider SET endpoint='/deployments/green/chat' WHERE provider_id=$1", f.provider)
	if chosen := choose(); chosen.provider != int64(f.provider) {
		t.Fatal("quota leaked into a different deployment")
	}
}
