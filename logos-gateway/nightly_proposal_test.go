package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func postProposal(t *testing.T, g *Gateway, body, media string, bearer ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/internal/nightly-proposal", strings.NewReader(body))
	r.Header.Set("Content-Type", media)
	for _, token := range bearer {
		r.Header.Add("Authorization", token)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w
}

func TestNightlyProposalValidatesInternalRequest(t *testing.T) {
	t.Setenv("LOGOS_INTERNAL_SECRET", "test-secret")
	g := &Gateway{}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/internal/nightly-proposal", nil))
	if w.Code != 405 {
		t.Fatalf("GET returned %d", w.Code)
	}
	for _, tc := range []struct {
		body, media string
		bearer      []string
		status      int
	}{
		{"{}", "application/json", nil, 401},
		{"{}", "application/json", []string{"Bearer test-secret", "Bearer test-secret"}, 401},
		{"{}", "text/plain", []string{"Bearer test-secret"}, 415},
		{strings.Repeat("x", 32769), "application/json", []string{"Bearer test-secret"}, 413},
		{"{}", "application/json", []string{"Bearer test-secret"}, 400},
		{"null", "application/json", []string{"Bearer test-secret"}, 400},
		{`{"model":"nightly","context":""}`, "application/json", []string{"Bearer test-secret"}, 400},
	} {
		if got := postProposal(t, g, tc.body, tc.media, tc.bearer...); got.Code != tc.status {
			t.Errorf("got %d, want %d", got.Code, tc.status)
		}
	}
}

func TestNightlyProposalUsesLiveAgentPinAndProviderCap(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable gateway database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_gateway_test" {
		t.Fatal("nightly proposal test requires logos_gateway_test")
	}
	t.Setenv("LOGOS_INTERNAL_SECRET", "test-secret")
	const body = `{"model":"nightly-test-model","instructions":"choose","context":"summary"}`
	const answer = `{"content":[{"type":"text","text":"done"}]}`
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Model, System string
			Messages      []struct{ Role, Content string }
			Stream        bool
			MaxTokens     int `json:"max_tokens"`
		}
		err := json.NewDecoder(r.Body).Decode(&input)
		if r.URL.Path != "/v1/messages" || r.Header.Get("Authorization") != "Bearer registered-test-key" ||
			r.Header.Get("anthropic-version") == "" || err != nil || input.Model != "nightly-test-model" ||
			input.System != "choose" || len(input.Messages) != 1 || input.Messages[0].Role != "user" ||
			input.Stream || input.MaxTokens != 256 {
			t.Errorf("unexpected provider request")
			w.WriteHeader(400)
			return
		}
		switch input.Messages[0].Content {
		case "oversized":
			io.WriteString(w, strings.Repeat("x", 65537))
		case "unavailable":
			w.WriteHeader(503)
		case "summary":
			io.WriteString(w, answer)
		default:
			t.Error("unexpected proposal context")
		}
	}))
	defer up.Close()
	var pid, mid int
	if err = db.QueryRow(`INSERT INTO providers(name,provider_type,cloud_provider_type,base_url,auth_name,auth_format,api_key) VALUES('nightly-test-provider','cloud','logos',$1,'Authorization','Bearer {}','fallback-test-key') RETURNING id`, up.URL).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM providers WHERE id=$1", pid)
	if err = db.QueryRow("INSERT INTO models(name) VALUES ('nightly-test-model') RETURNING id").Scan(&mid); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM models WHERE id=$1", mid)
	if _, err = db.Exec("INSERT INTO model_provider(provider_id,model_id,api_key) VALUES ($1,$2,'registered-test-key')", pid, mid); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM model_provider WHERE model_id=$1", mid)
	if _, err = db.Exec(`INSERT INTO agent_inference_settings(id, mode, model, provider_id, model_id, provider_base_url, updated_by) VALUES(1,'cloud','nightly-test-model',$1,$2,$3,'gateway-test')`, pid, mid, up.URL); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM agent_inference_settings WHERE updated_by='gateway-test'")
	g := Gateway{db: db, admission: newAdmission(db, ""), client: *up.Client()}
	if err = g.admission.refreshProviderCaps(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(content string, want int) {
		t.Helper()
		w := postProposal(t, &g, content, "application/json", "Bearer test-secret")
		if w.Code != want || (want == 200 && w.Body.String() != answer) {
			t.Fatalf("proposal returned %d %q, want %d", w.Code, w.Body.String(), want)
		}
	}
	check(body, 200)
	for _, context := range []string{"unavailable", "oversized"} {
		check(strings.Replace(body, "summary", context, 1), 503)
	}
	check(strings.Replace(body, "nightly-test-model", "different", 1), 503)
	g.maxInFlight = 1
	g.inFlight.Store(1)
	check(body, 503)
	g.inFlight.Store(0)
	g.activeRemote.Store(8)
	check(body, 503)
	g.activeRemote.Store(0)
	g.admission.caps.blocked.Store(&providerLease{time.Now().Add(time.Minute), map[int]bool{pid: true}})
	check(body, 402)
	if _, err = db.Exec("UPDATE providers SET base_url=$1 WHERE id=$2", up.URL+"/v1", pid); err != nil {
		t.Fatal(err)
	}
	check(body, 503)
}
