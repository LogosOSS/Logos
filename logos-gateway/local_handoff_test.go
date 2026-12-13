package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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

func TestPolicyRestrictsWorkerCandidatesWithoutPinningTheScheduler(t *testing.T) {
	const model = 99
	rows := []deployment{
		{model: model, provider: 11, kind: "logosnode", privacy: "LOCAL"},
		{model: model, provider: 12, kind: "logosnode", privacy: "THIRD_PARTY_HARDWARE"},
		{model: model, provider: 13, kind: "cloud", privacy: "CLOUD_IN_EU_BY_EU_PROVIDER"},
		{model: model, provider: 14, kind: "logosnode", privacy: "LOCAL"},
	}
	policy := namedPolicy{privacy: "LOCAL", cost: -1024}
	d, err := chooseNamed(rows, policy, "", "chat/completions")
	if err != nil || !slices.Equal(d.localCandidates, []int{11, 14}) {
		t.Fatalf("wrong local scheduling candidates: %v, error %v", d.localCandidates, err)
	}
	d, err = chooseNamed(rows, policy, "14", "chat/completions")
	if err != nil || d.provider != 14 || len(d.localCandidates) != 0 {
		t.Fatalf("worker pin lost: %v, error %v", d, err)
	}
}
