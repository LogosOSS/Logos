package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"logos.local/gateway/credentials"
)

// Caller carries the active key's policy and queue priority. A service token
// must revalidate its database identity on every use, including catalog reads.
type Caller struct {
	LocalRPM, LocalTPM                      *int64
	ID                                      int
	Team, User                              *int
	Name, Kind, Environment, Role, LogLevel string
	Priority, TeamPriority                  int
	Settings                                json.RawMessage
}

type KeyStore interface {
	Lookup(context.Context, string) (Caller, error)
	Agent(context.Context, int) (Caller, error)
}

const callerSQL = `SELECT k.id,k.team_id,k.user_id,coalesce(k.name,''),coalesce(k.key_type::text,''),coalesce(k.environment::text,''),
 coalesce(u.role::text,''),coalesce(k.log::text,'BILLING'),coalesce(k.default_priority,0),coalesce(t.priority,0),
 coalesce(k.settings,'{}'::jsonb),t.default_local_rpm_limit,t.default_local_tpm_limit FROM api_keys k LEFT JOIN users u ON u.id=k.user_id LEFT JOIN teams t ON t.id=k.team_id WHERE k.is_active
 AND k.internal_service IS NOT DISTINCT FROM $3::text
 AND (($2::bigint IS NULL AND k.key_value=$1::text) OR ($1::text IS NULL AND k.id=$2))`

// PreparePostgres reuses the lookup statement across requests. Every caller
// still reads the current key, team limits and policy from PostgreSQL.
func PreparePostgres(ctx context.Context, db *sql.DB) (Postgres, error) {
	stmt, err := db.PrepareContext(ctx, callerSQL)
	if err != nil {
		return Postgres{}, err
	}
	return Postgres{DB: db, caller: stmt}, nil
}

func (p Postgres) Close() error {
	if p.caller == nil {
		return nil
	}
	return p.caller.Close()
}

func (p Postgres) lookup(ctx context.Context, key, id, service any) (Caller, error) {
	var row *sql.Row
	if p.caller != nil {
		row = p.caller.QueryRowContext(ctx, key, id, service)
	} else {
		row = p.DB.QueryRowContext(ctx, callerSQL, key, id, service)
	}
	var c Caller
	err := row.Scan(&c.ID, &c.Team, &c.User, &c.Name, &c.Kind, &c.Environment, &c.Role, &c.LogLevel, &c.Priority, &c.TeamPriority, &c.Settings, &c.LocalRPM, &c.LocalTPM)
	return c, err
}

func (p Postgres) Lookup(ctx context.Context, key string) (Caller, error) {
	return p.lookup(ctx, key, nil, nil)
}
func (p Postgres) Agent(ctx context.Context, id int) (Caller, error) {
	return p.lookup(ctx, nil, id, "agent")
}

type Public struct {
	Store        KeyStore
	Secret       string
	AllowFailure func(*http.Request) bool
}

func headerKey(h http.Header) string {
	for _, name := range []string{"Logos_Key", "Logos-Key"} {
		if key := h.Get(name); key != "" {
			return key
		}
	}
	key := strings.TrimSpace(h.Get("Authorization"))
	if len(key) >= 7 && strings.EqualFold(key[:7], "Bearer ") {
		return strings.TrimSpace(key[7:])
	}
	return key
}

// PublicError writes the OpenAI-compatible envelope used by inference clients.
func PublicError(w http.ResponseWriter, status int, message string) {
	respond(w, status, map[string]any{"error": map[string]string{"type": PublicErrorType(status), "message": message}})
}

// PublicErrorType supplies the same default for local and upstream errors.
func PublicErrorType(status int) string {
	switch status {
	case 401:
		return "authentication_error"
	case 403:
		return "permission_error"
	case 404:
		return "not_found_error"
	case 409:
		return "conflict_error"
	case 429:
		return "rate_limit_error"
	case 504:
		return "timeout_error"
	}
	if status >= 400 && status < 500 {
		return "invalid_request_error"
	}
	return "api_error"
}

func (p *Public) Authenticate(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	c, ok := p.authenticate(w, r, nil)
	if tags := r.Header.Values(credentials.BatchPriorityHeader); len(tags) > 0 {
		r.Header.Del(credentials.BatchPriorityHeader)
		if ok && len(tags) == 1 && credentials.IsBatchPriority(tags[0], c.ID, p.Secret) {
			c.Priority = 1
		}
	}
	return c, ok
}

type BatchKeyStore interface {
	BatchKey(context.Context, int) (Caller, error)
}

func (p Postgres) BatchKey(ctx context.Context, id int) (Caller, error) {
	return p.lookup(ctx, nil, id, nil)
}

// AuthenticateBatch permits a batch-scoped credential only on the batch API.
func (p *Public) AuthenticateBatch(w http.ResponseWriter, r *http.Request, store BatchKeyStore) (Caller, bool) {
	return p.authenticate(w, r, store)
}

func (p *Public) authenticate(w http.ResponseWriter, r *http.Request, batch BatchKeyStore) (Caller, bool) {
	key := headerKey(r.Header)
	message := "Invalid or inactive logos key"
	var c Caller
	err := sql.ErrNoRows
	switch {
	case key == "":
		message = "Missing logos key"
	case batch != nil && strings.HasPrefix(key, "bc1."):
		if id, ok := credentials.VerifyBatch(key, p.Secret, time.Now()); ok {
			c, err = batch.BatchKey(r.Context(), id)
		}
	case strings.HasPrefix(key, "ac1.") && batch == nil:
		if id, ok := credentials.VerifyAgent(key, p.Secret, time.Now()); ok {
			c, err = p.Store.Agent(r.Context(), id)
		}
	default:
		c, err = p.Store.Lookup(r.Context(), key)
	}
	if err == nil {
		return c, true
	}
	if !errors.Is(err, sql.ErrNoRows) {
		PublicError(w, 503, "Identity database unavailable")
		return Caller{}, false
	}
	if p.AllowFailure != nil && !p.AllowFailure(r) {
		w.Header().Set("Retry-After", "60")
		PublicError(w, 429, "Too many failed authentication attempts")
	} else {
		PublicError(w, 401, message)
	}
	return Caller{}, false
}
