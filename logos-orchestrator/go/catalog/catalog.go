// Package catalog serves the permission-filtered model directory to inference clients.
package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"logos.local/gateway/modelnames"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type Model struct {
	Name, Description string
	Recommended       bool
	Aliases           []string
}

func (m Model) ModelNames() (string, []string) { return m.Name, m.Aliases }

type Store interface {
	Models(context.Context, int) ([]Model, error)
	Names(context.Context) ([]Model, error)
}
type Postgres struct{ DB *sql.DB }

const projection = `SELECT m.name,coalesce(m.description,''),coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'::json),m.recommended_default FROM models m`

func models(rows *sql.Rows, err error) ([]Model, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Model
	for rows.Next() {
		var m Model
		var aliases []byte
		if err := rows.Scan(&m.Name, &m.Description, &aliases, &m.Recommended); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(aliases, &m.Aliases); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

const grantedModelsSQL = identity.EffectiveDeploymentsSQL + projection + ` WHERE EXISTS (SELECT FROM effective_deployments d WHERE d.model_id=m.id) ORDER BY m.id`
const allNamesSQL = projection + " ORDER BY m.id"

func (p Postgres) Models(ctx context.Context, key int) ([]Model, error) {
	return models(p.DB.QueryContext(ctx, grantedModelsSQL, key))
}
func (p Postgres) Names(ctx context.Context) ([]Model, error) {
	return models(p.DB.QueryContext(ctx, allNamesSQL))
}

type Catalog struct {
	Warmup func(context.Context, int, string) (bool, error)
	Store  Store
	Auth   *identity.Public
	Stats  func(context.Context) map[string]worker.ContextWindow
	Start  time.Time
}

func (c *Catalog) Routes(m *http.ServeMux) {
	for _, prefix := range []string{"/v1/models", "/openai/models"} {
		m.HandleFunc("GET "+prefix, c.list)
		m.HandleFunc("GET "+prefix+"/{model...}", c.retrieve)
		m.HandleFunc("POST "+prefix+"/{model...}", c.warmup)
	}
}

func send(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (c *Catalog) list(w http.ResponseWriter, r *http.Request) {
	caller, ok := c.Auth.Authenticate(w, r)
	if !ok {
		return
	}
	items, err := c.Store.Models(r.Context(), caller.ID)
	if err != nil {
		identity.PublicError(w, 503, "Model catalog unavailable")
		return
	}
	stats := c.Stats(r.Context())
	data := make([]map[string]any, 0, len(items))
	if len(r.Header.Values("Anthropic-Version")) > 0 {
		names := items
		if caller.Role == "logos_admin" || caller.Role == "app_admin" {
			names, err = c.Store.Names(r.Context())
			if err != nil {
				identity.PublicError(w, 503, "Model catalog unavailable")
				return
			}
		}
		for _, m := range items {
			id := m.Name
			if lower := strings.ToLower(id); !strings.Contains(lower, "anthropic") && !strings.Contains(lower, "claude") {
				prefixed := "claude-" + id
				if matches := modelnames.Resolve(names, prefixed); len(matches) > 0 && matches[0].Name == id {
					id = prefixed
				}
			}
			limit := stats[m.Name]
			entry := modelnames.Anthropic(id, m.Name, m.Description, limit.Min, limit.Overall, c.Start)
			if m.Recommended {
				entry["logos_default"] = true
			}
			data = append(data, entry)
		}
		send(w, 200, modelnames.Page(data, r.URL.Query()))
		return
	}
	owners := map[string]string{}
	for _, m := range items {
		for _, alias := range m.Aliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if name, ok := owners[key]; ok && name != m.Name {
				owners[key] = ""
			} else {
				owners[key] = m.Name
			}
		}
	}
	for _, m := range items {
		limit := stats[m.Name]
		entry := modelnames.OpenAI(m.Name, limit.Min, limit.Max, limit.Overall, c.Start)
		if m.Recommended {
			entry["logos_default"] = true
		}
		data = append(data, entry)
		seen := map[string]bool{}
		for _, alias := range m.Aliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if !seen[key] && owners[key] == m.Name {
				data = append(data, modelnames.OpenAI(alias, limit.Min, limit.Max, limit.Overall, c.Start))
				seen[key] = true
			}
		}
	}
	send(w, 200, map[string]any{"object": "list", "data": data})
}

func (c *Catalog) model(w http.ResponseWriter, r *http.Request, requested string) (string, int, bool) {
	caller, ok := c.Auth.Authenticate(w, r)
	if !ok {
		return "", 0, false
	}
	items, err := c.Store.Models(r.Context(), caller.ID)
	if err != nil {
		identity.PublicError(w, 503, "Model catalog unavailable")
		return "", 0, false
	}
	name := ""
	for _, m := range items {
		if m.Name == requested {
			name = m.Name
			break
		}
	}
	if name == "" {
		if matches := modelnames.Resolve(items, requested); len(matches) > 0 {
			name = matches[0].Name
		}
	}
	if name == "" {
		identity.PublicError(w, 404, "Model not found or access denied")
		return "", 0, false
	}
	return name, caller.ID, true
}

func (c *Catalog) retrieve(w http.ResponseWriter, r *http.Request) {
	name, _, ok := c.model(w, r, r.PathValue("model"))
	if !ok {
		return
	}
	limit := c.Stats(r.Context())[name]
	send(w, 200, modelnames.OpenAI(name, limit.Min, limit.Max, limit.Overall, c.Start))
}

func (c *Catalog) warmup(w http.ResponseWriter, r *http.Request) {
	requested, ok := strings.CutSuffix(r.PathValue("model"), "/warmup")
	if !ok || requested == "" {
		identity.PublicError(w, 404, "Not found")
		return
	}
	name, key, ok := c.model(w, r, requested)
	if !ok {
		return
	}
	accepted := false
	if c.Warmup != nil {
		var err error
		accepted, err = c.Warmup(r.Context(), key, name)
		if err != nil {
			identity.PublicError(w, 503, "Warmup unavailable")
			return
		}
	}
	limit := c.Stats(r.Context())[name]
	state := "preparing"
	if limit.Min > 0 {
		state = "serving"
	}
	reply := map[string]any{"model": name, "status": state, "hint_accepted": accepted}
	if limit.Min > 0 {
		reply["max_model_len"] = limit.Min
		reply["max_model_len_current_min"] = limit.Min
	}
	if limit.Max > 0 {
		reply["max_model_len_current_max"] = limit.Max
	}
	if limit.Overall > 0 {
		reply["max_model_len_overall"] = limit.Overall
	}
	send(w, 202, reply)
}
