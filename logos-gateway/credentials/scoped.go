// Package credentials implements the shared wire formats for short-lived
// batch and internal agent tokens. Authorization still checks the active
// PostgreSQL identity when a token is issued or used.
package credentials

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const AgentLifetime = 60 * time.Second

type claims struct {
	Key      int    `json:"kid"`
	Expires  int64  `json:"exp"`
	Nonce    string `json:"nonce"`
	Issued   int64  `json:"iat,omitempty"`
	Audience string `json:"aud,omitempty"`
}

func mac(data, secret string) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write([]byte(data))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func issue(key int, secret string, issued time.Time, lifetime time.Duration, agent bool) (string, error) {
	if key <= 0 || secret == "" || lifetime <= 0 {
		return "", errors.New("missing identity, signing secret or lifetime")
	}
	b := make([]byte, 16)
	rand.Read(b)
	c := claims{Key: key, Expires: issued.Add(lifetime).Unix(), Nonce: hex.EncodeToString(b[:8])}
	prefix := "bc1."
	if agent {
		prefix = "ac1."
		c.Nonce = hex.EncodeToString(b)
		c.Issued = issued.Unix()
		c.Audience = "logos-agent-inference"
	}
	body, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(body)
	signed := payload
	if agent {
		signed = prefix + payload
	}
	return prefix + payload + "." + mac(signed, secret), nil
}
func IssueBatch(key int, secret string, issued time.Time, lifetime time.Duration) (string, error) {
	return issue(key, secret, issued, lifetime, false)
}
func IssueAgent(key int, secret string, issued time.Time) (string, error) {
	return issue(key, secret, issued, AgentLifetime, true)
}
func decode(token, secret, prefix string, limit int, agent bool) (claims, bool) {
	var c claims
	if secret == "" || len(token) > limit || !strings.HasPrefix(token, prefix) {
		return c, false
	}
	body, signature, ok := strings.Cut(token[len(prefix):], ".")
	if !ok {
		return c, false
	}
	signed := body
	if agent {
		signed = prefix + body
	}
	if !hmac.Equal([]byte(signature), []byte(mac(signed, secret))) {
		return c, false
	}
	data, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || json.Unmarshal(data, &c) != nil || c.Key <= 0 {
		return claims{}, false
	}
	return c, true
}
func VerifyBatch(token, secret string, now time.Time) (int, bool) {
	c, ok := decode(token, secret, "bc1.", 2048, false)
	if !ok || !now.Before(time.Unix(c.Expires, 0)) {
		return 0, false
	}
	return c.Key, true
}
func VerifyAgent(token, secret string, now time.Time) (int, bool) {
	c, ok := decode(token, secret, "ac1.", 1024, true)
	if !ok || c.Audience != "logos-agent-inference" || c.Expires-c.Issued != int64(AgentLifetime/time.Second) || c.Issued > now.Unix() || !now.Before(time.Unix(c.Expires, 0)) {
		return 0, false
	}
	return c.Key, true
}
