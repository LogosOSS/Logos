package batchapi

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/gateway/credentials"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
)

type keyStore struct{ active bool }

func (s *keyStore) Lookup(_ context.Context, key string) (identity.Caller, error) {
	if key == "developer" && s.active {
		return identity.Caller{ID: 7}, nil
	}
	return identity.Caller{}, sql.ErrNoRows
}
func (s *keyStore) Agent(context.Context, int) (identity.Caller, error) {
	return identity.Caller{}, sql.ErrNoRows
}
func (s *keyStore) BatchKey(_ context.Context, id int) (identity.Caller, error) {
	if id == 7 && s.active {
		return identity.Caller{ID: id}, nil
	}
	return identity.Caller{}, sql.ErrNoRows
}

func TestBatchGatewayOwnsOnlyBatchRoutesAndPreservesBody(t *testing.T) {
	received := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received++
		if r.URL.Path != "/jobs/openai/files" || r.URL.RawQuery != "purpose=batch" || r.Header.Get("X-Logos-Agent-Inference") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") == "" {
			t.Errorf("wrong target or headers")
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != "example" {
			t.Errorf("changed request body")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(201)
		fmt.Fprint(w, `{"id":"file-1"}`)
	}))
	defer server.Close()
	keys := &keyStore{true}
	auth := &identity.Public{Store: keys, Secret: "test"}
	proxy, err := gatewayclient.New(server.URL)
	api := &API{Gateway: proxy, Auth: auth, Keys: keys}
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	api.Routes(mux)
	call := func(path, key string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader("example"))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("X-Logos-Agent-Inference", "irrelevant")
		r.Header.Set("Cookie", "irrelevant")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s returned %d wanted %d", path, w.Code, want)
		}
	}
	token, _ := credentials.IssueBatch(7, "test", time.Now(), time.Minute)
	agent, _ := credentials.IssueAgent(7, "test", time.Now())
	call("/jobs/openai/files?purpose=batch", "developer", 201)
	call("/jobs/openai/files?purpose=batch", token, 201)
	call("/jobs/openai/files?purpose=batch", agent, 401)
	call("/internal/other", token, 404)
	keys.active = false
	call("/v1/batches", token, 401)
	if received != 2 {
		t.Fatalf("forwarded %d requests", received)
	}
}

func TestBatchMirrorsPreserveExecutionSelectionAndLoggingConsent(t *testing.T) {
	keys := &keyStore{true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer developer" || r.Header.Get("X-Logos-Provider") != "fixture" || r.Header.Get("X-Logos-Batch-Execution") != "provider" || r.Header.Get("Logos-Logging") != "NO" {
			http.Error(w, "gateway lost authentication, routing or logging consent", 400)
			return
		}
		if r.Header.Get("X-Logos-Role") != "" || r.Header.Get("X-Logos-Agent-Inference") != "" || r.Header.Get("Cookie") != "" {
			http.Error(w, "unexpected authority forwarded", 400)
			return
		}
		w.WriteHeader(202)
		fmt.Fprint(w, r.Method+" "+r.URL.RequestURI())
	}))
	defer server.Close()
	proxy, err := gatewayclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	api := API{Gateway: proxy, Auth: &identity.Public{Store: keys}, Keys: keys}
	mux := http.NewServeMux()
	api.Routes(mux)
	for _, prefix := range []string{"/v1", "/openai", "/jobs/v1", "/jobs/openai"} {
		for _, op := range []string{"GET /files", "POST /files", "GET /files/file-1", "DELETE /files/file-1", "GET /files/file-1/content", "GET /batches", "POST /batches", "GET /batches/batch-1", "POST /batches/batch-1/cancel"} {
			method, path, _ := strings.Cut(op, " ")
			target := prefix + path + "?after=abc%2F123"
			r := httptest.NewRequest(method, target, nil)
			r.Header.Set("Authorization", "Bearer developer")
			r.Header.Set("X-Logos-Provider", "fixture")
			r.Header.Set("X-Logos-Batch-Execution", "provider")
			r.Header.Set("Logos-Logging", "NO")
			r.Header.Set("X-Logos-Role", "app_admin")
			r.Header.Set("X-Logos-Agent-Inference", "irrelevant")
			r.Header.Set("Cookie", "irrelevant")
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != 202 || w.Body.String() != method+" "+target {
				t.Fatalf("%s %s returned %d %q", method, target, w.Code, w.Body.String())
			}
		}
	}
}

func TestBatchForwardsAcceptedRawAuthorizationToTheGateway(t *testing.T) {
	keys := &keyStore{true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer developer" || r.Header.Get("X-Logos-Batch-Execution") != "logos" || r.Header.Get("Logos_Logging") != "FULL" {
			http.Error(w, "missing gateway credentials, execution choice or consent", 401)
			return
		}
		w.WriteHeader(201)
	}))
	defer server.Close()
	proxy, err := gatewayclient.New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	api := API{Gateway: proxy, Auth: &identity.Public{Store: keys}, Keys: keys}
	mux := http.NewServeMux()
	api.Routes(mux)
	r := httptest.NewRequest("POST", "/jobs/v1/files", nil)
	r.Header.Set("Authorization", "developer")
	r.Header.Set("X-Logos-Batch-Execution", "logos")
	r.Header.Set("Logos_Logging", "FULL")
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != 201 {
		t.Fatalf("raw authorization failed on second hop: %d", w.Code)
	}
}

func TestBatchUnavailableGatewayDoesNotBypassAuthOrPathChecks(t *testing.T) {
	keys := &keyStore{true}
	api := API{Auth: &identity.Public{Store: keys}, Keys: keys}
	mux := http.NewServeMux()
	api.Routes(mux)
	for _, tc := range []struct {
		path, key string
		want      int
	}{
		{"/v1/files/file%2Fother/content", "developer", 400},
		{"/v1/files/file-1/unknown", "developer", 404},
		{"/jobs/v1/batches", "inactive", 401},
		{"/openai/batches", "developer", 503},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set("Logos-Key", tc.key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s returned %d, want %d", tc.path, w.Code, tc.want)
		}
	}
}
