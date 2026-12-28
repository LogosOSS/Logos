package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type NodeSettings struct {
	Settings map[string]json.RawMessage `json:"settings"`
	Revision int64                      `json:"revision"`
	Imported bool                       `json:"yaml_imported"`
}
type NodeSettingsStore interface {
	Settings(context.Context, int64) (NodeSettings, error)
	ImportSettings(context.Context, int64, map[string]json.RawMessage) (bool, error)
}

func (p Postgres) Settings(ctx context.Context, id int64) (NodeSettings, error) {
	s := NodeSettings{Settings: map[string]json.RawMessage{}}
	var raw []byte
	err := p.DB.QueryRowContext(ctx, `SELECT settings,settings_revision,yaml_imported_at IS NOT NULL FROM node_settings WHERE provider_id=$1`, id).Scan(&raw, &s.Revision, &s.Imported)
	if errors.Is(err, sql.ErrNoRows) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &s.Settings)
	}
	return s, err
}
func (p Postgres) ImportSettings(ctx context.Context, id int64, values map[string]json.RawMessage) (bool, error) {
	raw, err := json.Marshal(values)
	if err != nil {
		return false, err
	}
	var rev int64
	err = p.DB.QueryRowContext(ctx, `INSERT INTO node_settings(provider_id,settings,settings_revision,yaml_imported_at,updated_at)
	VALUES($1,$2::jsonb,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)
	ON CONFLICT(provider_id) DO UPDATE SET settings=EXCLUDED.settings,settings_revision=1,yaml_imported_at=CURRENT_TIMESTAMP,
	updated_at=CURRENT_TIMESTAMP,updated_by=NULL WHERE node_settings.settings_revision=0 AND node_settings.yaml_imported_at IS NULL
	RETURNING settings_revision`, id, string(raw)).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// The YAML import uses Python's default ASCII JSON representation for its per-setting byte limit.
func pythonJSONSize(raw json.RawMessage) int {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var v any
	if err := decoder.Decode(&v); err != nil {
		return 1 << 30
	}
	return jsonValueSize(v)
}
func jsonValueSize(value any) int {
	switch v := value.(type) {
	case nil:
		return 4
	case bool:
		if v {
			return 4
		}
		return 5
	case json.Number:
		literal := string(v)
		if strings.ContainsAny(literal, ".eE") {
			n, err := v.Float64()
			if err == nil {
				format := byte('f')
				if abs := math.Abs(n); abs != 0 && (abs < 1e-4 || abs >= 1e16) {
					format = 'e'
				}
				literal = strconv.FormatFloat(n, format, -1, 64)
				if format == 'f' && !strings.Contains(literal, ".") {
					literal += ".0"
				}
			}
		}
		if literal == "-0" {
			return 1
		}
		return len(literal)
	case string:
		size := 2
		for _, r := range v {
			switch {
			case r == '"' || r == '\\' || r == '\b' || r == '\t' || r == '\n' || r == '\f' || r == '\r':
				size += 2
			case r > 0xffff:
				size += 12
			case r < 32 || r == 127 || r >= utf8.RuneSelf:
				size += 6
			default:
				size++
			}
		}
		return size
	case []any:
		size := 2 + max(0, len(v)-1)*2
		for _, element := range v {
			size += jsonValueSize(element)
		}
		return size
	case map[string]any:
		size := 2 + max(0, len(v)-1)*2
		for key, element := range v {
			size += jsonValueSize(key) + 2 + jsonValueSize(element)
		}
		return size
	default:
		return 1 << 30
	}
}

func (a *API) workerIdentity(w http.ResponseWriter, r *http.Request, key string) (Admission, bool) {
	data, err := a.Identities.Provider(r.Context(), key)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, 404, map[string]string{"detail": "Provider not found for this API key"})
		return data, false
	}
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return data, false
	}
	return data, true
}
func (a *API) nodeSettings(w http.ResponseWriter, r *http.Request, importing bool) {
	if !a.secure(r, false) {
		writeJSON(w, 400, map[string]string{"detail": "TLS is required for logosnode auth/session endpoints"})
		return
	}
	input := struct {
		Key      *string                    `json:"shared_key"`
		Settings map[string]json.RawMessage `json:"settings"`
	}{Settings: map[string]json.RawMessage{}}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&input); err != nil || input.Key == nil || (importing && (len(input.Settings) > 32 || input.Settings == nil)) {
		writeJSON(w, 422, map[string]string{"detail": "Invalid node settings request"})
		return
	}
	node, ok := a.workerIdentity(w, r, *input.Key)
	if !ok {
		return
	}
	if !importing {
		values, err := a.NodeSettings.Settings(r.Context(), node.Provider)
		if err != nil {
			writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
			return
		}
		writeJSON(w, 200, values)
		return
	}
	known := map[string]json.RawMessage{}
	for k, v := range input.Settings {
		if slices.Contains([]string{"global_extra_args", "gpu_devices", "auto_reboot_on_stuck_gpu", "gpu_poll_interval", "gpu_performance_score"}, k) && pythonJSONSize(v) <= 64*1024 {
			known[k] = v
		}
	}
	won, err := a.NodeSettings.ImportSettings(r.Context(), node.Provider, known)
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	writeJSON(w, 200, map[string]bool{"imported": won})
}
