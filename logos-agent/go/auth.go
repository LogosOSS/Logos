package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type principal struct {
	subject, name string
}

func enabled(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

type jwk struct {
	Kty, Kid, Use, Alg string
	N, E, Crv, X, Y    string
}

func unsigned(value string) (*big.Int, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	return new(big.Int).SetBytes(raw), true
}

func (k jwk) public(algorithm string) (crypto.PublicKey, error) {
	if k.Alg != "" && k.Alg != algorithm {
		return nil, errors.New("key algorithm mismatch")
	}
	if k.Kty == "RSA" && strings.HasPrefix(algorithm, "RS") {
		n, nok := unsigned(k.N)
		e, eok := unsigned(k.E)
		if nok && n.Sign() > 0 && eok && e.IsInt64() && e.Int64() >= 3 && e.Int64() <= 1<<31-1 && e.Bit(0) == 1 {
			return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
		}
	}
	if k.Kty == "EC" {
		var curve elliptic.Curve
		switch {
		case k.Crv == "P-256" && algorithm == "ES256":
			curve = elliptic.P256()
		case k.Crv == "P-384" && algorithm == "ES384":
			curve = elliptic.P384()
		}
		x, xok := unsigned(k.X)
		y, yok := unsigned(k.Y)
		if curve != nil && xok && yok && curve.IsOnCurve(x, y) {
			return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
		}
	}
	return nil, errors.New("invalid signing key")
}

var errJWKS = errors.New("Identity provider unreachable")
var errJWKSConfig = errors.New("KEYCLOAK_JWKS_URI is not configured")

type operatorAuth struct {
	mu      sync.Mutex
	keys    map[string]jwk
	expires time.Time
}

func (a *operatorAuth) signingKey(ctx context.Context, kid, algorithm string) (crypto.PublicKey, error) {
	uri := os.Getenv("KEYCLOAK_JWKS_URI")
	if uri == "" {
		return nil, errJWKSConfig
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if k, ok := a.keys[kid]; ok && time.Now().Before(a.expires) {
		return k.public(algorithm)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return nil, errJWKS
	}
	client := http.Client{Timeout: 10 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		return nil, errJWKS
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, errJWKS
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	const maxBundle = 4 << 20
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBundle+1))
	if err != nil || len(body) > maxBundle || json.Unmarshal(body, &set) != nil {
		return nil, errJWKS
	}
	keys := make(map[string]jwk, len(set.Keys))
	for _, k := range set.Keys {
		if k.Kid != "" && (k.Use == "" || k.Use == "sig") {
			keys[k.Kid] = k
		}
	}
	a.keys = keys
	a.expires = time.Now().Add(time.Hour)
	k, ok := keys[kid]
	if !ok {
		return nil, errJWKS
	}
	return k.public(algorithm)
}

func validAudience(claims jwt.MapClaims, expected string) bool {
	if expected == "" || claims["azp"] == expected {
		return true
	}
	switch aud := claims["aud"].(type) {
	case string:
		return aud == expected
	case []any:
		for _, entry := range aud {
			if v, ok := entry.(string); ok && v == expected {
				return true
			}
		}
	}
	return false
}

func (a *agentAPI) requireOperator(w http.ResponseWriter, r *http.Request) (principal, bool) {
	if enabled("LOGOS_AGENT_AUTH_DISABLED") {
		if !enabled("LOGOS_AGENT_DEV_MODE") {
			reject(w, 500, "LOGOS_AGENT_AUTH_DISABLED requires LOGOS_AGENT_DEV_MODE")
			return principal{}, false
		}
		return principal{"dev", "dev"}, true
	}
	scheme, bearer, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		w.Header().Set("WWW-Authenticate", "Bearer")
		reject(w, 401, "Missing bearer token")
		return principal{}, false
	}
	options := []jwt.ParserOption{jwt.WithValidMethods([]string{"RS256", "RS384", "RS512", "ES256", "ES384"}), jwt.WithIssuedAt()}
	if issuer := os.Getenv("KEYCLOAK_ISSUER_URI"); issuer != "" {
		options = append(options, jwt.WithIssuer(issuer))
	}
	claims := jwt.MapClaims{}
	_, err := jwt.ParseWithClaims(strings.TrimSpace(bearer), claims, func(t *jwt.Token) (any, error) {
		kid, _ := t.Header["kid"].(string)
		return a.auth.signingKey(r.Context(), kid, t.Method.Alg())
	}, options...)
	if err != nil {
		switch {
		case errors.Is(err, errJWKSConfig):
			reject(w, 503, errJWKSConfig.Error())
		case errors.Is(err, errJWKS):
			reject(w, 503, errJWKS.Error())
		case errors.Is(err, jwt.ErrTokenExpired):
			reject(w, 401, "Token expired")
		default:
			reject(w, 401, "Invalid token")
		}
		return principal{}, false
	}
	audience := setting("KEYCLOAK_AUDIENCE", setting("KEYCLOAK_CLIENT_ID", "logos"))
	if !validAudience(claims, audience) {
		reject(w, 401, fmt.Sprintf("Invalid token: required audience '%s' is missing", audience))
		return principal{}, false
	}
	sub, _ := claims["sub"].(string)
	sub, ok = canonicalUUID(sub)
	if !ok {
		reject(w, 401, "Invalid token subject")
		return principal{}, false
	}
	role, err := a.store.role(r.Context(), sub)
	if err != nil {
		reject(w, 503, "Logos authorization unavailable")
		return principal{}, false
	}
	if role != "logos_admin" {
		reject(w, 403, "Logos role logos_admin is required")
		return principal{}, false
	}
	name, _ := claims["preferred_username"].(string)
	if name == "" {
		name, _ = claims["email"].(string)
	}
	if name == "" {
		name = sub
	}
	return principal{sub, name}, true
}

func (d database) role(ctx context.Context, subject string) (string, error) {
	var role string
	err := d.QueryRowContext(ctx, "SELECT role FROM users WHERE keycloak_id=$1::uuid AND is_active", subject).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return role, err
}
