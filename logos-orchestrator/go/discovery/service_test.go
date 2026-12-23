package discovery

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloudListingUsesAuthenticatedCursorAndContext(t *testing.T) {
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("X-Credential") != "test {fixture}" || r.Header.Get("Authorization") != "" {
			t.Errorf("wrong request %s", r.URL.Path)
		}
		count.Add(1)
		if r.URL.Query().Get("after_id") == "model-a" {
			fmt.Fprint(w, `{"data":[{"id":"model-b","owned_by":"logos","context_window":2048}]}`)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"model-a","owned_by":"logos","max_model_len_current_min":32,"max_model_len_current_max":64,"max_model_len_overall":128}],"has_more":true,"last_id":"model-a"}`)
	}))
	defer server.Close()
	c, err := cloudModels(t.Context(), server.Client(), provider{URL: server.URL, Header: "X-Credential", Format: "test {{{0}}}", Key: "fixture"})
	if err != nil || count.Load() != 2 || !c.Logos || c.Models["model-a"].Overall != 128 || c.Models["model-b"].Min != 2048 {
		t.Fatalf("catalog: %v, %v", c, err)
	}
	if _, err := checkedURL("http://provider.invalid", true); err == nil {
		t.Fatal("plaintext provider credential accepted")
	}
}
func TestPartialListingRejectsRepeatedCursor(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":[{"id":"first"}],"has_more":true,"last_id":"repeat"}`)
	}))
	defer server.Close()
	if _, err := cloudModels(t.Context(), server.Client(), provider{URL: server.URL}); err == nil {
		t.Fatal("accepted incomplete listing")
	}
}
func useDefaultBatchProbing(t *testing.T) {
	t.Helper()
	const key = "LOGOS_AZURE_BATCH_PROBE_ENABLED"
	t.Setenv(key, "")
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
}

func TestAzureBatchProbeSetting(t *testing.T) {
	useDefaultBatchProbing(t)
	if !New(nil, "", nil).probe {
		t.Fatal("missing setting disabled batch checks")
	}

	for _, tc := range []struct {
		value   string
		enabled bool
	}{{"true", true}, {"TRUE", true}, {"false", false}, {"", false}, {"1", false}} {
		t.Setenv("LOGOS_AZURE_BATCH_PROBE_ENABLED", tc.value)
		if got := New(nil, "", nil).probe; got != tc.enabled {
			t.Errorf("probe setting %q: got %t, want %t", tc.value, got, tc.enabled)
		}
	}
}

func TestAzureUsesInteractiveDeployment(t *testing.T) {
	got := azurePlan(provider{URL: "https://upstream.invalid"}, []deployment{{ID: "sample", Model: "sample"}, {ID: "interactive", Model: "sample"}, {ID: "failed", Model: "unused", Status: "failed"}}, map[string]bool{"sample": true})
	if len(got.Models) != 1 || !strings.Contains(got.Models["sample"].Endpoint, "/deployments/interactive/chat/completions?") {
		t.Fatal(got)
	}
}
func TestTriggersCoalesceWhileDiscoveryIsRunning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	s := &schedule{enabled: true, interval: time.Hour, wake: make(chan struct{}, 1)}
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.run(ctx, func(ctx context.Context) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
	}()
	defer func() { cancel(); <-done }()
	<-entered
	for range 20 {
		s.trigger()
	}
	if !s.busy() {
		t.Fatal("lost running refresh")
	}
	release <- struct{}{}
	<-entered
	release <- struct{}{}
	select {
	case <-entered:
		t.Fatal("duplicate refresh")
	case <-time.After(10 * time.Millisecond):
	}
}
