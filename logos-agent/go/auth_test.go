package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type roleFixture struct {
	fixtureStore
	roleName string
}

func (s roleFixture) role(_ context.Context, subject string) (string, error) {
	if subject != fixtureID {
		return "", errors.New("invalid subject passed to database")
	}
	return s.roleName, s.check
}
func TestOperatorSigningKeysAndActiveRole(t *testing.T) {
	api := setup(t, roleFixture{fixtureStore{}, "logos_admin"}, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	t.Setenv("KEYCLOAK_ISSUER_URI", "fixture-issuer")
	t.Setenv("KEYCLOAK_AUDIENCE", "fixture-client")
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	first := jwk{Kty: "EC", Kid: "first", Use: "sig", Alg: "ES256", Crv: "P-256", X: enc(ec.X.Bytes()), Y: enc(ec.Y.Bytes())}
	second := jwk{Kty: "RSA", Kid: "second", Use: "sig", Alg: "RS256", N: enc(rsaKey.N.Bytes()), E: enc(big.NewInt(int64(rsaKey.E)).Bytes())}
	var keys atomic.Value
	keys.Store([]jwk{first})
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		json.NewEncoder(w).Encode(map[string]any{"keys": keys.Load()})
	}))
	defer server.Close()
	t.Setenv("KEYCLOAK_JWKS_URI", server.URL)
	base := jwt.MapClaims{"sub": fixtureID, "iss": "fixture-issuer", "azp": "fixture-client", "exp": time.Now().Add(time.Hour).Unix()}
	sign := func(method jwt.SigningMethod, id string, key any, overrides jwt.MapClaims) string {
		claims := maps.Clone(base)
		maps.Copy(claims, overrides)
		token := jwt.NewWithClaims(method, claims)
		token.Header["kid"] = id
		raw, err := token.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return "Bearer " + raw
	}
	check := func(bearer string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/sessions/7/events", nil)
		req.Header.Set("Authorization", bearer)
		api.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("status %d, want %d: %s", w.Code, want, w.Body)
		}
		return w
	}
	if w := check("", 401); w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatal("missing challenge")
	}
	for _, tc := range []struct {
		claims jwt.MapClaims
		status int
	}{
		{nil, 200}, {jwt.MapClaims{"azp": nil, "aud": []string{"other", "fixture-client"}}, 200},
		{jwt.MapClaims{"azp": nil, "aud": "fixture-client"}, 200}, {jwt.MapClaims{"azp": "different"}, 401},
		{jwt.MapClaims{"sub": "unknown"}, 401}, {jwt.MapClaims{"iss": "another"}, 401},
		{jwt.MapClaims{"exp": time.Now().Add(-time.Hour).Unix()}, 401}, {jwt.MapClaims{"nbf": time.Now().Add(time.Hour).Unix()}, 401},
		{jwt.MapClaims{"iat": time.Now().Add(time.Hour).Unix()}, 401},
	} {
		check(sign(jwt.SigningMethodES256, "first", ec, tc.claims), tc.status)
	}
	if count := fetches.Load(); count != 1 {
		t.Fatalf("%d JWKS fetches for a static key", count)
	}
	keys.Store([]jwk{second})
	valid := sign(jwt.SigningMethodRS256, "second", rsaKey, nil)
	check(valid, 200)
	if count := fetches.Load(); count != 2 {
		t.Fatalf("JWKS rotation caused %d fetches", count)
	}
	check(sign(jwt.SigningMethodRS256, "first", rsaKey, nil), 503)
	check(sign(jwt.SigningMethodES256, "second", ec, nil), 401)
	api.store = roleFixture{fixtureStore{}, "app_admin"}
	check(valid, 403)
	api.store = roleFixture{fixtureStore{errors.New("database down")}, ""}
	check(valid, 503)
	t.Setenv("KEYCLOAK_JWKS_URI", "")
	check(valid, 503)
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "yes")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "false")
	check("", 500)
	api.store = fixtureStore{}
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	check("", 200)
}
