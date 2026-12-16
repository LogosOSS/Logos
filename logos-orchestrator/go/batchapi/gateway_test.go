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
