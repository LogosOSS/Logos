package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/gateway/credentials"
)

type identities struct{ err error }

func (s identities) ActiveAgentID(context.Context) (int, error)        { return 9, s.err }
func (s identities) ActiveKey(_ context.Context, id int) (bool, error) { return id == 3, s.err }
func TestIssuerResponseContracts(t *testing.T) {
	i := &Issuer{Secret: "testing", BatchTTL: 5 * time.Minute, Store: identities{}}
	mux := http.NewServeMux()
	i.Routes(mux)
	call := func(method, path, auth, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/internal/"+path+"_credentials", strings.NewReader(body))
		r.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s => %d %s", method, path, w.Code, w.Body.String())
		}
		return w
	}
	w := call("GET", "agent", "Bearer testing", "", 200)
	if key, ok := credentials.VerifyAgent(w.Header().Get("X-Logos-Agent-Token"), "testing", time.Now()); !ok || key != 9 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("agent token")
	}
	w = call("POST", "batch", "testing", `{"api_key_id":3}`, 200)
	var v struct {
		Credential string
		Expires    int `json:"expires_in"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if key, ok := credentials.VerifyBatch(v.Credential, "testing", time.Now()); !ok || key != 3 || v.Expires != 300 {
		t.Fatal("batch token")
	}
	for _, invalid := range []string{"{", "[]", `{"api_key_id":null}`, `{"api_key_id":true}`, `{"api_key_id":3.0}`, `{"api_key_id":"3"}`} {
		call("POST", "batch", "testing", invalid, 400)
	}
	call("POST", "batch", "testing", `{"api_key_id":7}`, 404)
	call("POST", "batch", "other", `{}`, 401)
	i.Store = identities{sql.ErrNoRows}
	call("GET", "agent", "testing", "", 403)
	i.Store = identities{errors.New("connection failed")}
	call("GET", "agent", "testing", "", 503)
	call("POST", "batch", "testing", `{"api_key_id":3}`, 503)
	i.Secret = ""
	call("GET", "agent", "", "", 403)
	call("POST", "batch", "", "{}", 403)
}
