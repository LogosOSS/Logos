package worker

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type registerCall struct{ name, address, privacy, secret string }

func (c *registerCall) Register(_ context.Context, admin, name, address, privacy, secret string) (int64, error) {
	if admin != "admin" {
		return 0, sql.ErrNoRows
	}
	if privacy == "other" {
		return 0, errPrivacy
	}
	if name == "db-error" {
		return 0, errors.New("connection failed")
	}
	c.name, c.address, c.privacy, c.secret = name, address, privacy, secret
	return 12, nil
}

func TestRegistrationContract(t *testing.T) {
	c := &registerCall{}
	a := API{Registrar: c}
	for _, tc := range []struct {
		body string
		code int
	}{
		{`{}`, 422},
		{`{"logos_key":"admin","provider_name":"node"}`, 422},
		{`{"logos_key":"admin","provider_name":" ","privacy_level":"LOCAL"}`, 400},
		{`{"logos_key":"developer","provider_name":"node","privacy_level":"LOCAL"}`, 403},
		{`{"logos_key":"admin","provider_name":"node","privacy_level":"other"}`, 422},
		{`{"logos_key":"admin","provider_name":"db-error","privacy_level":"LOCAL"}`, 503},
		{`{"logos_key":"admin","provider_name":" node ","privacy_level":"THIRD_PARTY_HARDWARE","base_url":" https://node.internal "}`, 200},
	} {
		rec := httptest.NewRecorder()
		a.register(rec, httptest.NewRequest(http.MethodPost, nodePath+"register", strings.NewReader(tc.body)))
		if rec.Code != tc.code {
			t.Fatalf("%s gave %d: %s", tc.body, rec.Code, rec.Body)
		}
		if tc.code == 200 {
			var out struct {
				ID  int64  `json:"provider_id"`
				Key string `json:"shared_key"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			b, err := base64.RawURLEncoding.DecodeString(out.Key)
			if out.ID != 12 || c.name != "node" || c.privacy != "THIRD_PARTY_HARDWARE" || c.address != "https://node.internal" || out.Key != c.secret || err != nil || len(b) != 48 || rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatal("incorrect bootstrap response")
			}
		}
	}
}
