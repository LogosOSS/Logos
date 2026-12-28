package identity

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"logos.local/gateway/credentials"
)

type Store interface {
	ActiveAgentID(context.Context) (int, error)
	ActiveKey(context.Context, int) (bool, error)
}
type Postgres struct {
	DB     *sql.DB
	caller *sql.Stmt
}

func (p Postgres) ActiveAgentID(ctx context.Context) (int, error) {
	var id int
	err := p.DB.QueryRowContext(ctx, "SELECT id FROM api_keys WHERE internal_service='agent' AND is_active").Scan(&id)
	return id, err
}
func (p Postgres) ActiveKey(ctx context.Context, id int) (bool, error) {
	var found bool
	err := p.DB.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM api_keys WHERE id=$1 AND is_active)", id).Scan(&found)
	return found, err
}

type Issuer struct {
	Store    Store
	Secret   string
	BatchTTL time.Duration
}

func (i *Issuer) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /internal/agent_credentials", i.agent)
	m.HandleFunc("POST /internal/batch_credentials", i.batch)
}
func respond(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func detail(w http.ResponseWriter, code int, s string) {
	respond(w, code, map[string]string{"detail": s})
}

// AuthorizeInternal checks the service-to-service credential before reading any state.
func AuthorizeInternal(w http.ResponseWriter, r *http.Request, secret, disabled string) bool {
	if code, message := InternalAccess(r, secret, disabled); code != 0 {
		detail(w, code, message)
		return false
	}
	return true
}

// InternalAccess validates the shared secret for endpoints with their own error envelope.
func InternalAccess(r *http.Request, secret, disabled string) (int, string) {
	if secret == "" {
		return 403, disabled
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if !hmac.Equal([]byte(token), []byte(secret)) {
		return 401, "Invalid or missing internal secret"
	}
	return 0, ""
}
func (i *Issuer) agent(w http.ResponseWriter, r *http.Request) {
	if !AuthorizeInternal(w, r, i.Secret, "Internal agent credentials disabled") {
		return
	}
	id, err := i.Store.ActiveAgentID(r.Context())
	if errors.Is(err, sql.ErrNoRows) {
		detail(w, 403, "Internal agent identity is missing or disabled")
		return
	}
	if err != nil {
		detail(w, 503, "Identity database unavailable")
		return
	}
	token, err := credentials.IssueAgent(id, i.Secret, time.Now())
	if err != nil {
		detail(w, 500, "Cannot issue credential")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Logos-Agent-Token", token)
	respond(w, 200, struct{}{})
}
func (i *Issuer) batch(w http.ResponseWriter, r *http.Request) {
	if !AuthorizeInternal(w, r, i.Secret, "Internal batch credential endpoint disabled") {
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 50<<20))
	if err != nil || !json.Valid(data) {
		detail(w, 400, "Invalid JSON body")
		return
	}
	var input struct {
		ID *int `json:"api_key_id"`
	}
	if json.Unmarshal(data, &input) != nil || input.ID == nil {
		detail(w, 400, "A batch credential needs an integer 'api_key_id'.")
		return
	}
	found, err := i.Store.ActiveKey(r.Context(), *input.ID)
	if err != nil {
		detail(w, 503, "Identity database unavailable")
		return
	}
	if !found {
		detail(w, 404, fmt.Sprintf("No such active API key: %d.", *input.ID))
		return
	}
	token, err := credentials.IssueBatch(*input.ID, i.Secret, time.Now(), i.BatchTTL)
	if err != nil {
		detail(w, 500, "Cannot issue credential")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, 200, map[string]any{"credential": token, "expires_in": int(i.BatchTTL / time.Second)})
}
