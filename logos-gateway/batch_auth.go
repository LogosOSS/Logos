package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

type batchToken struct {
	Key     int    `json:"kid"`
	Expires int64  `json:"exp"`
	Nonce   string `json:"nonce"`
}

func batchSetting(name string, fallback int) int {
	n, err := strconv.Atoi(os.Getenv(name))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func signBatchToken(payload, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func verifyBatchToken(token, secret string, now time.Time) (int, bool) {
	if !strings.HasPrefix(token, "bc1.") || len(token) > 2048 || secret == "" {
		return 0, false
	}
	payload, sig, ok := strings.Cut(token[4:], ".")
	if !ok || !hmac.Equal([]byte(sig), []byte(signBatchToken(payload, secret))) {
		return 0, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	var c batchToken
	if err != nil || json.Unmarshal(raw, &c) != nil || c.Key <= 0 || !now.Before(time.Unix(c.Expires, 0)) {
		return 0, false
	}
	return c.Key, true
}

func (g *Gateway) issueBatchCredential(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reject(w, "Method not allowed", 405)
		return
	}
	secret := os.Getenv("LOGOS_INTERNAL_SECRET")
	if secret == "" {
		reject(w, "Internal batch credential endpoint disabled", 403)
		return
	}
	auth := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !hmac.Equal([]byte(secret), []byte(auth)) {
		reject(w, "Invalid or missing internal secret", 401)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
	var rec struct {
		ID int `json:"api_key_id"`
	}
	if err != nil || json.Unmarshal(body, &rec) != nil || rec.ID <= 0 {
		reject(w, "A batch credential needs an integer api_key_id", 400)
		return
	}
	var exists bool
	if err = g.db.QueryRowContext(r.Context(), "SELECT EXISTS(SELECT 1 FROM api_keys WHERE id=$1 AND is_active AND internal_service IS NULL)", rec.ID).Scan(&exists); err != nil {
		reject(w, "Gateway database unavailable", 503)
		return
	}
	if !exists {
		reject(w, "No such active API key", 404)
		return
	}
	var nonce [8]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		reject(w, "Cannot issue credential", 500)
		return
	}
	ttl := batchSetting("LOGOS_BATCH_CREDENTIAL_TTL_S", 300)
	bytes, err := json.Marshal(batchToken{rec.ID, time.Now().Unix() + int64(ttl), hex.EncodeToString(nonce[:])})
	if err != nil {
		reject(w, "Cannot issue credential", 500)
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(bytes)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"credential": "bc1." + payload + "." + signBatchToken(payload, secret), "expires_in": ttl})
}

func (g *Gateway) batchCredentialAuth(ctx context.Context, credential string) (gatewayKey, admissionPolicy, error) {
	var k gatewayKey
	var p admissionPolicy
	id, ok := verifyBatchToken(credential, os.Getenv("LOGOS_INTERNAL_SECRET"), time.Now())
	if !ok {
		return k, p, sql.ErrNoRows
	}
	var settings string
	var rpm, tpm int64
	err := g.db.QueryRowContext(ctx, `SELECT ak.id,coalesce(ak.team_id,0),coalesce(ak.user_id,0),ak.environment,
 coalesce(ak.log::text,'BILLING'),ak.key_type::text,coalesce(ak.settings::text,'{}'),
 coalesce(t.default_cloud_rpm_limit,0),coalesce(t.default_cloud_tpm_limit,0)
 FROM api_keys ak LEFT JOIN teams t ON t.id=ak.team_id WHERE ak.id=$1 AND ak.is_active AND ak.internal_service IS NULL`, id).
		Scan(&k.id, &k.team, &k.user, &k.environment, &k.level, &p.kind, &settings, &rpm, &tpm)
	p.rpm, p.tpm = resolveQuotas(settings, rpm, tpm)
	return k, p, err
}

type batchError struct {
	status        int
	code, message string
}

func (e *batchError) Error() string                    { return e.message }
func batchFail(status int, code, message string) error { return &batchError{status, code, message} }
func writeBatchError(w http.ResponseWriter, err error) {
	var e *batchError
	if !errors.As(err, &e) {
		e = &batchError{503, "batch_unavailable", "Batch service unavailable"}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": e.message, "type": "invalid_request_error", "code": e.code, "param": nil}})
}
