package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

type ConfigEntry struct {
	Model      string         `json:"model_name"`
	Capability map[string]any `json:"capability"`
	Overrides  map[string]any `json:"overrides"`
}

func (e *ConfigEntry) UnmarshalJSON(raw []byte) error {
	var input struct {
		Model      *string        `json:"model_name"`
		Capability map[string]any `json:"capability"`
		Overrides  map[string]any `json:"overrides"`
	}
	input.Capability = map[string]any{}
	input.Overrides = map[string]any{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(&input); err != nil {
		return err
	}
	if input.Model == nil || utf8.RuneCountInString(*input.Model) > 256 || input.Capability == nil || input.Overrides == nil {
		return errors.New("invalid model configuration entry")
	}
	e.Model, e.Capability, e.Overrides = *input.Model, input.Capability, input.Overrides
	return nil
}

type NodeConfig struct {
	Revision int64           `json:"revision"`
	Imported bool            `json:"yaml_imported"`
	Entries  json.RawMessage `json:"entries"`
}
type NodeConfigStore interface {
	Config(context.Context, int64) (NodeConfig, error)
	ImportConfig(context.Context, int64, []ConfigEntry) (bool, ConfigEffects, error)
}

func (p Postgres) Config(ctx context.Context, id int64) (NodeConfig, error) {
	var c NodeConfig
	err := p.DB.QueryRowContext(ctx, `SELECT coalesce(s.config_revision,0),s.yaml_imported_at IS NOT NULL, coalesce((
	SELECT jsonb_agg(jsonb_build_object('model_name',model_name,'capability',capability,'overrides',overrides) ORDER BY position,id)
	FROM node_model_config WHERE provider_id=p.id),'[]'::jsonb) FROM providers p LEFT JOIN node_config_state s ON s.provider_id=p.id WHERE p.id=$1`, id).Scan(&c.Revision, &c.Imported, &c.Entries)
	return c, err
}
func (p Postgres) ImportConfig(ctx context.Context, id int64, entries []ConfigEntry) (bool, ConfigEffects, error) {
	var effects ConfigEffects
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, effects, err
	}
	defer tx.Rollback()
	names := modelList(entries)
	if err = lockConfigStates(ctx, tx, id, names); err != nil {
		return false, effects, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE node_config_state SET yaml_imported_at=CURRENT_TIMESTAMP,config_revision=config_revision+1
        WHERE provider_id=$1 AND yaml_imported_at IS NULL AND config_revision=0 AND NOT EXISTS(SELECT FROM node_model_config WHERE provider_id=$1)`, id)
	if err != nil {
		return false, effects, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return false, effects, err
	}
	other, err := otherEntries(ctx, tx, id, names)
	if err != nil {
		return false, effects, err
	}
	stored := ConfigPlan{submitted: entries}.carry(other)
	if err = insertEntries(ctx, tx, id, stored, "yaml_import", nil); err != nil {
		return false, effects, err
	}
	for i, entry := range stored {
		if entry.allowsRemoteCode() && !entries[i].allowsRemoteCode() {
			if err = effects.approve(ctx, tx, id, entry.Model); err != nil {
				return false, effects, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return false, ConfigEffects{}, err
	}
	return true, effects, nil
}

func configNames(entries []ConfigEntry) []string {
	var problems []string
	seen := map[string]bool{}
	for i, e := range entries {
		name := strings.TrimSpace(e.Model)
		switch {
		case name == "":
			problems = append(problems, "model_name must not be blank")
		case seen[name]:
			problems = append(problems, name+": listed twice")
		}
		seen[name] = true
		entries[i].Model = name
	}
	return problems
}

func settingRepr(value any) string {
	switch v := value.(type) {
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case string:
		q := "'"
		if strings.Contains(v, "'") && !strings.Contains(v, "\"") {
			q = "\""
		}
		escaped := strconv.Quote(v)
		escaped = escaped[1 : len(escaped)-1]
		if q == "'" {
			escaped = strings.ReplaceAll(strings.ReplaceAll(escaped, `\"`, `"`), "'", "\\'")
		}
		return q + escaped + q
	case []any:
		items := make([]string, len(v))
		for i, element := range v {
			items[i] = settingRepr(element)
		}
		return "[" + strings.Join(items, ", ") + "]"
	case map[string]any:
		items := make([]string, 0, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			items = append(items, settingRepr(key)+": "+settingRepr(v[key]))
		}
		return "{" + strings.Join(items, ", ") + "}"
	default:
		return fmt.Sprint(v)
	}
}

func configWarnings(entries []ConfigEntry) []string {
	warnings := []string{}
	for _, entry := range entries {
		for _, key := range slices.Sorted(maps.Keys(entry.Capability)) {
			capability := entry.Capability[key]
			override, present := entry.Overrides[key]
			if present && !reflect.DeepEqual(capability, override) {
				warnings = append(warnings, fmt.Sprintf("%s: '%s' differs between capability (%s) and overrides (%s)", entry.Model, key, settingRepr(capability), settingRepr(override)))
			}
		}
	}
	return warnings
}

func (a *API) nodeConfig(w http.ResponseWriter, r *http.Request, importing bool) {
	if !a.secure(r, false) {
		writeJSON(w, 400, map[string]string{"detail": "TLS is required for logosnode auth/session endpoints"})
		return
	}
	var input struct {
		Key     *string       `json:"shared_key"`
		Entries []ConfigEntry `json:"entries"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&input); err != nil || input.Key == nil || (importing && (input.Entries == nil || len(input.Entries) > 1000)) {
		writeJSON(w, 422, map[string]string{"detail": "Invalid node configuration request"})
		return
	}
	node, ok := a.workerIdentity(w, r, *input.Key)
	if !ok {
		return
	}
	if !importing {
		data, err := a.NodeConfig.Config(r.Context(), node.Provider)
		if err != nil {
			writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
			return
		}
		writeJSON(w, 200, data)
		return
	}
	if problems := configNames(input.Entries); len(problems) > 0 {
		writeJSON(w, 400, map[string]string{"error": strings.Join(problems, "; ")})
		return
	}
	won, effects, err := a.NodeConfig.ImportConfig(r.Context(), node.Provider, input.Entries)
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	warnings := []string{}
	if won {
		Operations{Registry: a.Registry}.applyConfigEffects(r.Context(), effects)
		warnings = configWarnings(input.Entries)
	}
	writeJSON(w, 200, map[string]any{"imported": won, "warnings": warnings})
}

func (a *API) adminNodeConfig(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Key      *string `json:"logos_key"`
		Provider *int64  `json:"provider_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&q); err != nil || q.Key == nil || q.Provider == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider request"})
		return
	}
	if !a.requireAdmin(w, r, *q.Key) {
		return
	}
	c, err := a.NodeConfig.Config(r.Context(), *q.Provider)
	if errors.Is(err, sql.ErrNoRows) {
		writeJSON(w, 404, map[string]string{"error": fmt.Sprintf("Provider %d not found", *q.Provider)})
		return
	}
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return
	}
	writeJSON(w, 200, struct {
		NodeConfig
		ID int64 `json:"provider_id"`
	}{c, *q.Provider})
}
