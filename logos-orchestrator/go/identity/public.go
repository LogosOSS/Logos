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
 coalesce(k.settings,'{}'::jsonb),t.default_local_rpm_limit,t.default_local_tpm_limit FROM api_keys k LEFT JOIN users u ON u.id=k.user_id LEFT JOIN teams t ON t.id=k.team_id WHERE k.is_active AND `

func scanCaller(row *sql.Row) (Caller, error) {
	var c Caller
	err := row.Scan(&c.ID, &c.Team, &c.User, &c.Name, &c.Kind, &c.Environment, &c.Role, &c.LogLevel, &c.Priority, &c.TeamPriority, &c.Settings, &c.LocalRPM, &c.LocalTPM)
	return c, err
}

const byBearerSQL = callerSQL + "k.internal_service IS NULL AND k.key_value=$1"
const byServiceIDSQL = callerSQL + "k.internal_service='agent' AND k.id=$1"

func (p Postgres) Lookup(ctx context.Context, key string) (Caller, error) {
	return scanCaller(p.DB.QueryRowContext(ctx, byBearerSQL, key))
}
func (p Postgres) Agent(ctx context.Context, id int) (Caller, error) {
	return scanCaller(p.DB.QueryRowContext(ctx, byServiceIDSQL, id))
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

func (p *Public) Authenticate(w http.ResponseWriter, r *http.Request) (Caller, bool) {
	key := headerKey(r.Header)
	message := "Invalid or inactive logos key"
	var c Caller
	err := sql.ErrNoRows
	switch {
	case key == "":
		message = "Missing logos key"
	case strings.HasPrefix(key, "ac1."):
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
		detail(w, 503, "Identity database unavailable")
		return Caller{}, false
	}
	if p.AllowFailure != nil && !p.AllowFailure(r) {
		w.Header().Set("Retry-After", "60")
		detail(w, 429, "Too many failed authentication attempts")
	} else {
		detail(w, 401, message)
	}
	return Caller{}, false
}
