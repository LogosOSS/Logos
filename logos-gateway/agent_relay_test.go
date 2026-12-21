package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"logos.local/gateway/credentials"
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

type agentSearchDB struct {
	priceStub
	active bool
}

func (d *agentSearchDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *agentSearchDB) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if !strings.Contains(query, "id=$1 AND is_active AND internal_service='agent'") || len(args) != 1 || args[0].Value != int64(42) {
		return nil, fmt.Errorf("unexpected agent lookup")
	}
	return &stubResult{value: d.active}, nil
}

func TestLocalAgentServerSearch(t *testing.T) {
	const secret = "test-internal-secret"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	token, err := credentials.IssueAgent(42, secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store := &agentSearchDB{active: true}
	db := sql.OpenDB(store)
	defer db.Close()
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Logos-Agent-Relay-Secret") != "" || r.URL.Path != "/v1/messages" {
			t.Error("local request did not retain only the signed agent identity")
		}
		if strings.Contains(string(raw), "web_search_") || !strings.Contains(string(raw), `"input_schema"`) {
			t.Error("expected a local model turn with the server search tool translated")
		}
		fmt.Fprint(w, `{"type":"message","role":"assistant","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`)
	}))
	defer model.Close()
	proxy, err := orchestratorProxy(model.URL)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{db: db, local: proxy}
	send := func(path, bearer, body string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("X-Logos-Agent-Inference", "local")
		r.Header.Set("X-Logos-Agent-Relay-Secret", secret)
		r.Header.Set("X-Logos-Client-Tag", "agent:192.0.2.1")
		r.Header.Set("Authorization", "Bearer "+bearer)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if want == 200 && strings.Contains(body, `"stream":true`) {
			if w.Code != want || !strings.Contains(w.Body.String(), `"model":"test-local"`) || !strings.Contains(w.Body.String(), "message_stop") {
				t.Errorf("incomplete search stream: %s", w.Body.String())
			}
			return
		}
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), "server_tool_use") {
			t.Errorf("%s status %d, want %d, body %s", path, w.Code, want, w.Body.String())
		}
	}
	const body = `{"model":"test-local","tools":[{"type":"web_search_20250305","name":"web_search"}],"messages":[{"role":"user","content":"hello"}]}`
	send("/v1/messages", token, body, 200)
	send("/v1/messages", token, strings.Replace(body, "{", `{"stream":true,`, 1), 200)
	send("/v1/messages", token, strings.Replace(body, "web_search_", `web\u005fsearch_`, 1), 200)
	send("/v1/messages", "ac1.invalid", body, 401)
	send("/v1/web-search", token, `{}`, 422)
	store.active = false
	send("/v1/messages", token, body, 401)
	send("/v1/web-search", token, `{}`, 401)
	if g.localRequests.Load() != 3 || g.cloudRequests.Load() != 0 {
		t.Fatal("unexpected model requests")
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
