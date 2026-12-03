package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAgentRequestContract(t *testing.T) {
	for _, body := range []string{`{"model":"granted","messages":[{"type":"text","text":"hello"}]}`, `{"model":"granted","x":1e999}`} {
		if !permittedAgentBody([]byte(body), "granted") {
			t.Errorf("rejected valid request %s", body)
		}
	}
	for _, body := range []string{`{"model":"other"}`, `{"model":"granted","model":"granted"}`, `{"model":"granted","nested":{"a":1,"a":2}}`, `{"model":"granted"} {}`, `{}`, `[]`, `{"model":null}`} {
		if permittedAgentBody([]byte(body), "granted") {
			t.Errorf("accepted invalid request %s", body)
		}
	}
	for _, base := range []string{"https://remote.test", "https://REMOTE.TEST:443/v1/"} {
		if target, ok := agentTarget(base); !ok || target != "https://remote.test/v1/messages" {
			t.Errorf("invalid target for %s: %q", base, target)
		}
	}
	for _, base := range []string{"http://remote.test", "https://remote.test?", "https://remote.test#", "https://remote.test/v2", "https://remote.test:70000", "https://u@remote.test/v1"} {
		if _, ok := agentTarget(base); ok {
			t.Errorf("accepted target %q", base)
		}
	}
}

func TestAgentSessionRelayPostgres(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_GATEWAY_TEST_DSN for the disposable schema")
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	t.Setenv("LOGOS_INTERNAL_SECRET", "session-test")
	const model = "agent-gateway-test"
	token := strings.Repeat("c", 43)
	hash := sha256.Sum256([]byte(token))
	upstreamErr := make(chan error, 1)
	disconnected := make(chan struct{})
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/messages" || r.Header.Get("Authorization") != "Bearer provider-test-key" ||
			r.Header.Get("X-Logos-Client-Tag") != "" || r.Header.Get("X-Logos-Agent-Relay-Secret") != "" || r.Header.Get("anthropic-beta") != "feature-1" {
			upstreamErr <- fmt.Errorf("unexpected provider request path or headers")
			w.WriteHeader(400)
			return
		}
		upstreamErr <- nil
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: ready\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(disconnected)
	}))
	defer up.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := db.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	insert := func(q string, args ...any) int {
		t.Helper()
		var id int
		if e := db.QueryRow(q, args...).Scan(&id); e != nil {
			t.Fatal(e)
		}
		return id
	}
	pid := insert(`INSERT INTO providers(name,provider_type,cloud_provider_type,base_url,auth_name,auth_format,api_key) VALUES('agent-gateway-test','cloud','logos',$1,'Authorization','Bearer {}','provider-test-key') RETURNING id`, up.URL)
	defer db.Exec("DELETE FROM providers WHERE id=$1", pid)
	mid := insert("INSERT INTO models(name) VALUES ($1) RETURNING id", model)
	defer db.Exec("DELETE FROM models WHERE id=$1", mid)
	exec("INSERT INTO model_provider(provider_id,model_id) VALUES ($1,$2)", pid, mid)
	defer db.Exec("DELETE FROM model_provider WHERE provider_id=$1 AND model_id=$2", pid, mid)
	wid := insert("INSERT INTO agent_workspaces(name,volume_name,created_by) VALUES ('gateway-contract','gateway-contract','test') RETURNING id")
	defer db.Exec("DELETE FROM agent_workspaces WHERE id=$1", wid)
	sid := insert(`INSERT INTO agent_sessions(workspace_id,task,status,created_by,model,inference_provider_id,inference_model_id,inference_base_url,inference_grant_hash)
		VALUES ($1,'test','running','test',$2,$3,$4,$5,$6) RETURNING id`, wid, model, pid, mid, up.URL, hex.EncodeToString(hash[:]))
	defer db.Exec("DELETE FROM agent_sessions WHERE id=$1", sid)
	a := newAdmission(db, "")
	if e := a.refreshProviderCaps(t.Context()); e != nil {
		t.Fatal(e)
	}
	g := Gateway{db: db, admission: a, client: *up.Client()}
	server := httptest.NewServer(&g)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	request := func(tag string) *http.Response {
		t.Helper()
		r, e := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/messages?beta=true", strings.NewReader(`{"model":"agent-gateway-test"}`))
		if e != nil {
			t.Fatal(e)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Logos-Agent-Inference", "cloud")
		r.Header.Set("X-Logos-Agent-Relay-Secret", "session-test")
		r.Header.Set("X-Logos-Client-Tag", tag)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("anthropic-beta", "feature-1")
		resp, e := server.Client().Do(r)
		if e != nil {
			t.Fatal(e)
		}
		return resp
	}
	resp := request("agent:127.0.0.1")
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d %s", resp.StatusCode, msg)
	}
	if e := <-upstreamErr; e != nil {
		t.Fatal(e)
	}
	foreign := request("agent:127.0.0.2")
	foreign.Body.Close()
	if foreign.StatusCode != 401 {
		t.Fatalf("unexpected tag returned %d", foreign.StatusCode)
	}
	exec("UPDATE agent_sessions SET status='paused' WHERE id=$1", sid)
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("provider stream survived grant revocation")
	}
}
