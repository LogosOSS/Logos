package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/synctest"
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

func TestLocalAgentSearchAcrossTokenExpiry(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprintf("revoked=%t", revoke), func(t *testing.T) {
			const secret = "test-internal-secret"
			t.Setenv("LOGOS_INTERNAL_SECRET", secret)
			mockSearchTransport(t, func(*http.Request) (*http.Response, error) { return searchHTTPReply(200, searchPage), nil })
			synctest.Test(t, func(t *testing.T) {
				token, err := credentials.IssueAgent(42, secret, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				store := &agentSearchDB{active: true}
				db := sql.OpenDB(store)
				defer db.Close()
				proxy, err := orchestratorProxy("http://orchestrator.test")
				if err != nil {
					t.Fatal(err)
				}
				turns := 0
				proxy.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					turns++
					bearer := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
					if id, ok := credentials.VerifyAgent(bearer, secret, time.Now()); !ok || id != 42 {
						t.Errorf("invalid agent credential on turn %d", turns)
					}
					if turns == 1 {
						time.Sleep(credentials.AgentLifetime + time.Second)
						store.active = !revoke
						return searchHTTPReply(200, `{"type":"message","content":[{"type":"tool_use","id":"fixture","name":"web_search","input":{"query":"term"}}],"stop_reason":"tool_use"}`), nil
					}
					if bearer == token {
						t.Error("expired bearer reused")
					}
					return searchHTTPReply(200, `{"type":"message","content":[{"type":"text","text":"done"}],"stop_reason":"end_turn"}`), nil
				})
				g := &Gateway{db: db, local: proxy}
				r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"test-local","tools":[{"type":"web_search_20250305"}],"messages":[{"role":"user","content":"hello"}]}`))
				r.Header.Set("X-Logos-Agent-Inference", "local")
				r.Header.Set("X-Logos-Agent-Relay-Secret", secret)
				r.Header.Set("X-Logos-Client-Tag", "agent:192.0.2.1")
				r.Header.Set("Authorization", "Bearer "+token)
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				g.ServeHTTP(w, r)
				if revoke {
					if w.Code != 401 || turns != 1 {
						t.Fatalf("revoked agent got %d after %d turns", w.Code, turns)
					}
				} else if w.Code != 200 || turns != 2 || !strings.Contains(w.Body.String(), "done") {
					t.Fatalf("status %d after %d turns: %s", w.Code, turns, w.Body.String())
				}
			})
		})
	}
}

func TestAgentDispatchFailureAccounting(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		panic(http.ErrAbortHandler) // The provider read the request but its response was lost.
	}))
	defer up.Close()
	dialFailure := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "remote.test", IsNotFound: true}
	}}
	for _, tc := range []struct {
		name          string
		transport     http.RoundTripper
		chargeUnknown bool
	}{
		{"dial failed", dialFailure, false},
		{"response lost after dispatch", up.Client().Transport, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := Gateway{client: http.Client{Transport: tc.transport}}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, up.URL, strings.NewReader(`{"model":"test"}`))
			if err != nil {
				t.Fatal(err)
			}
			var c capture
			if resp, err := g.dispatchAgent(req, &c); err == nil {
				resp.Body.Close()
				t.Fatal("expected a transport error")
			}
			if c.chargeUnknown != tc.chargeUnknown {
				t.Fatalf("chargeUnknown = %v, want %v", c.chargeUnknown, tc.chargeUnknown)
			}
		})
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
		body, err := io.ReadAll(r.Body)
		if err != nil {
			upstreamErr <- err
			w.WriteHeader(400)
			return
		}
		upstreamErr <- nil
		if !strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"type":"message","content":[{"type":"text","text":"ready"}],"usage":{"input_tokens":10,"output_tokens":4}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":6,\"output_tokens\":0}}}\n\n")
		io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":3}}\n\n")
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
	defer db.Exec("DELETE FROM log_entry WHERE provider_id=$1", pid)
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
	request := func(tag string, stream bool) *http.Response {
		t.Helper()
		body := `{"model":"agent-gateway-test"}`
		if stream {
			body = `{"model":"agent-gateway-test","stream":true}`
		}
		r, e := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/messages?beta=true", strings.NewReader(body))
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
	jsonResponse := request("agent:127.0.0.1", false)
	jsonBody, _ := io.ReadAll(jsonResponse.Body)
	jsonResponse.Body.Close()
	if jsonResponse.StatusCode != 200 || !strings.Contains(string(jsonBody), `"input_tokens":10`) {
		t.Fatalf("JSON status %d %s", jsonResponse.StatusCode, jsonBody)
	}
	if e := <-upstreamErr; e != nil {
		t.Fatal(e)
	}
	var firstID, recordedProvider, recordedModel int
	var firstCost int64
	var firstStatus, sourceKind string
	var sourceSession int64
	var sourceWorkspace int
	var firstFinal bool
	e = db.QueryRow(`SELECT id,provider_id,model_id,settled_cost_micro_cents,result_status,cost_finalized,
		classification_statistics #>> '{source,kind}',(classification_statistics #>> '{source,session_id}')::bigint,
		(classification_statistics #>> '{source,workspace_id}')::integer
		FROM log_entry WHERE request_id LIKE 'gw-agent-%' AND classification_statistics #>> '{source,session_id}'=$1
		ORDER BY id LIMIT 1`, fmt.Sprint(sid)).Scan(&firstID, &recordedProvider, &recordedModel, &firstCost, &firstStatus, &firstFinal,
		&sourceKind, &sourceSession, &sourceWorkspace)
	if e != nil || recordedProvider != pid || recordedModel != mid || firstCost <= 0 || firstStatus != "success" || !firstFinal ||
		sourceKind != "agent_relay" || sourceSession != int64(sid) || sourceWorkspace != wid {
		t.Fatalf("JSON relay accounting: id=%d provider=%d model=%d cost=%d status=%s final=%v source=%s/%d/%d err=%v",
			firstID, recordedProvider, recordedModel, firstCost, firstStatus, firstFinal, sourceKind, sourceSession, sourceWorkspace, e)
	}
	exec(`INSERT INTO provider_spend_policies(provider_id,effective_month,limit_micro_cents)
		VALUES($1,(date_trunc('month',now() AT TIME ZONE 'UTC')-interval '1 month')::date,$2)`, pid, firstCost)
	a.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute), providers: map[int]bool{}})
	blocked := request("agent:127.0.0.1", false)
	blocked.Body.Close()
	if blocked.StatusCode != 402 {
		t.Fatalf("stale cap snapshot admitted a second relay: %d", blocked.StatusCode)
	}
	// Clearing the current limit must supersede the older cap and still record a reservation.
	exec(`INSERT INTO provider_spend_policies(provider_id,effective_month,limit_micro_cents)
		VALUES($1,date_trunc('month',now() AT TIME ZONE 'UTC')::date,NULL)`, pid)
	if e := a.refreshProviderCaps(t.Context()); e != nil {
		t.Fatal(e)
	}
	resp := request("agent:127.0.0.1", true)
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		msg, _ := io.ReadAll(resp.Body)
		t.Fatalf("SSE after clearing spend limit: status %d %s", resp.StatusCode, msg)
	}
	if e := <-upstreamErr; e != nil {
		t.Fatal(e)
	}
	var streamID int
	if e := db.QueryRow(`SELECT id FROM log_entry WHERE request_id LIKE 'gw-agent-%' AND id<>$1 AND result_status IS NULL
		AND classification_statistics #>> '{source,session_id}'=$2 ORDER BY id DESC LIMIT 1`, firstID, fmt.Sprint(sid)).Scan(&streamID); e != nil {
		t.Fatal(e)
	}
	exec("UPDATE log_entry SET timestamp_request=now()-interval '2 days' WHERE id=$1", streamID)
	if e := a.reconcileStale(t.Context()); e != nil {
		t.Fatal(e)
	}
	var activeStatus sql.NullString
	if e := db.QueryRow("SELECT result_status FROM log_entry WHERE id=$1", streamID).Scan(&activeStatus); e != nil || activeStatus.Valid {
		t.Fatalf("active relay reservation was swept: %v, %v", activeStatus, e)
	}
	foreign := request("agent:127.0.0.2", false)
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
	_, _ = io.Copy(io.Discard, resp.Body)
	var streamCost int64
	var streamStatus string
	var streamFinal bool
	var prompt, completion int64
	e = db.QueryRow(`SELECT le.settled_cost_micro_cents,le.result_status,le.cost_finalized,
		coalesce(max(ut.token_count) FILTER (WHERE tt.name='prompt_tokens'),-1),
		coalesce(max(ut.token_count) FILTER (WHERE tt.name='completion_tokens'),-1)
		FROM log_entry le LEFT JOIN usage_tokens ut ON ut.log_entry_id=le.id LEFT JOIN token_types tt ON tt.id=ut.type_id
		WHERE le.request_id LIKE 'gw-agent-%' AND le.id<>$1 AND le.classification_statistics #>> '{source,session_id}'=$2
		GROUP BY le.id ORDER BY le.id DESC LIMIT 1`, firstID, fmt.Sprint(sid)).Scan(&streamCost, &streamStatus, &streamFinal, &prompt, &completion)
	if e != nil || streamCost <= 0 || streamStatus != "error" || !streamFinal || prompt != 6 || completion != 3 {
		t.Fatalf("SSE relay accounting: cost=%d status=%s final=%v usage=%d/%d err=%v", streamCost, streamStatus, streamFinal, prompt, completion, e)
	}
}
