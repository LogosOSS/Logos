package worker

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/lib/pq"
)

var errPrivacy = errors.New("unknown privacy level")

type ProviderRegistration struct {
	Key     *string `json:"logos_key"`
	Name    *string `json:"provider_name"`
	BaseURL string  `json:"base_url"`
	Privacy *string `json:"privacy_level"`
}

type Registrar interface {
	Register(context.Context, string, string, string, string, string) (int64, error)
}

// Register checks admin membership and inserts the provider in the same transaction.
// A successful credential is visible only once its deployment inventory exists.
func (p Postgres) Register(ctx context.Context, admin, name, address, privacy, sharedKey string) (int64, error) {
	var cloud *string
	host := address
	if !strings.Contains(host, "://") {
		host = "//" + host
	}
	if u, err := url.Parse(host); err == nil {
		domain := strings.ToLower(u.Hostname())
		if domain == "openai.azure.com" || strings.HasSuffix(domain, ".openai.azure.com") {
			v := "azure"
			cloud = &v
		}
	}
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO providers(name,base_url,auth_name,auth_format,provider_type,api_key,privacy_level,cloud_provider_type)
	SELECT $2,$3,'','{}','logosnode',$4,$5,$6 WHERE EXISTS (
	SELECT FROM api_keys k JOIN users u ON u.id=k.user_id WHERE k.key_value=$1 AND k.is_active AND k.internal_service IS NULL AND u.role='logos_admin')
	RETURNING id`, admin, name, address, sharedKey, privacy, cloud).Scan(&id)
	var pgErr *pq.Error
	if errors.As(err, &pgErr) && pgErr.Code == "22P02" {
		return 0, errPrivacy
	}
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO logosnode_provider_keys(provider_id) VALUES($1)", id); err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (a *API) register(w http.ResponseWriter, r *http.Request) {
	var data ProviderRegistration
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&data); err != nil || data.Key == nil || data.Name == nil || data.Privacy == nil || *data.Privacy == "" {
		writeJSON(w, 422, map[string]string{"detail": "logos_key, provider_name and privacy_level are required"})
		return
	}
	name := strings.TrimSpace(*data.Name)
	if name == "" {
		writeJSON(w, 400, map[string]string{"detail": "provider_name is required"})
		return
	}
	var key [48]byte
	rand.Read(key[:])
	secret := base64.RawURLEncoding.EncodeToString(key[:])
	id, err := a.Registrar.Register(r.Context(), *data.Key, name, strings.TrimSpace(data.BaseURL), *data.Privacy, secret)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		writeJSON(w, 403, map[string]string{"detail": "Logos Admin access required"})
	case errors.Is(err, errPrivacy):
		writeJSON(w, 422, map[string]string{"detail": "Unknown privacy_level"})
	case err != nil:
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
	default:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, 200, map[string]any{"provider_id": id, "provider_name": name, "provider_type": "logosnode", "shared_key": secret})
	}
}
