package main

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"logos.local/gateway/credentials"
)

func batchSetting(name string, fallback int) int {
	n, err := strconv.Atoi(os.Getenv(name))
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

func (g *Gateway) checkBatchSubmission(ctx context.Context, key int) error {
	var can bool
	err := g.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM api_keys ak JOIN users u ON u.id=ak.user_id WHERE ak.id=$1 AND ak.is_active
 AND ak.internal_service IS NULL AND ak.key_type='developer' AND u.is_active AND u.role IN ('app_admin','logos_admin'))`, key).Scan(&can)
	if err != nil {
		return err
	}
	if !can {
		return batchFail(403, "batch_admin_required", "App Admin access required to create a batch")
	}
	return nil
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
	ttl := batchSetting("LOGOS_BATCH_CREDENTIAL_TTL_S", 300)
	credential, err := credentials.IssueBatch(rec.ID, secret, time.Now(), time.Duration(ttl)*time.Second)
	if err != nil {
		reject(w, "Cannot issue credential", 500)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"credential": credential, "expires_in": ttl})
}

func (g *Gateway) batchCredentialAuth(ctx context.Context, credential string) (gatewayKey, admissionPolicy, error) {
	var k gatewayKey
	var p admissionPolicy
	id, ok := credentials.VerifyBatch(credential, os.Getenv("LOGOS_INTERNAL_SECRET"), time.Now())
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
