package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var catalogStart = time.Now().UTC().Truncate(time.Second)

type catalogEntry struct {
	deployment
	description               string
	minimum, current, overall int
	cloud, local, allGranted  bool
	vision, functionCalling   *bool
	// recommended marks the one model a Logos admin set as the start model of
	// coding tools. Listings carry it as logos_default on the model's own id.
	recommended bool
}

// Scope context measurements to the same deployments a key can use. The
// capability registry supplies a fallback window only for cloud deployments.
const catalogSQL = `WITH granted AS MATERIALIZED (
	SELECT ed.model_id,ed.provider_id,p.provider_type,m.name FROM allowed_key_model_deployments ed
	JOIN providers p ON p.id=ed.provider_id JOIN models m ON m.id=ed.model_id WHERE ed.api_key_id=$1
), windows AS (
	SELECT g.model_id,bool_or(g.provider_type='cloud') cloud,bool_or(g.provider_type<>'cloud') local,
	min(c.context_current_min) FILTER(WHERE c.context_current_min>0) min_window,
	max(c.context_current_max) FILTER(WHERE c.context_current_max>0) max_window,
	max(c.context_overall) FILTER(WHERE c.context_overall>0) overall,
	max(h.max_reported_context_length) FILTER(WHERE h.max_reported_context_length>0) historic
	FROM granted g LEFT JOIN cloud_model_context c ON c.provider_id=g.provider_id AND c.model_name=g.name
	LEFT JOIN model_profiles h ON h.provider_id=g.provider_id AND h.model_name=g.name GROUP BY g.model_id
)
SELECT m.id,m.name,coalesce(m.description,''),w.cloud,w.local,
 NOT EXISTS(SELECT FROM model_provider mp WHERE mp.model_id=m.id AND NOT EXISTS(
 SELECT FROM granted g WHERE g.model_id=mp.model_id AND g.provider_id=mp.provider_id)),
 coalesce(w.min_window,0),coalesce(w.max_window,w.min_window,0),
 greatest(coalesce(w.overall,w.max_window,w.min_window,0),coalesce(w.historic,0)),
 greatest(cap.max_input_tokens,0),
 coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'),
 m.recommended_default,cap.supports_vision,cap.supports_function_calling
 FROM windows w JOIN models m ON m.id=w.model_id
 LEFT JOIN model_capabilities cap ON cap.model_id=m.id ORDER BY m.id`

func (g *Gateway) catalog(ctx context.Context, key int) ([]catalogEntry, error) {
	rows, err := g.db.QueryContext(ctx, catalogSQL, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []catalogEntry
	for rows.Next() {
		var m catalogEntry
		var aliases []byte
		var fallback int
		if err := rows.Scan(&m.model, &m.name, &m.description, &m.cloud, &m.local, &m.allGranted,
			&m.minimum, &m.current, &m.overall, &fallback, &aliases, &m.recommended, &m.vision, &m.functionCalling); err != nil {
			return nil, err
		}
		if m.cloud && m.minimum == 0 && m.current == 0 && m.overall == 0 {
			m.minimum, m.current, m.overall = fallback, fallback, fallback
		}
		if err := json.Unmarshal(aliases, &m.aliases); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
func (m catalogEntry) openAI(id string) map[string]any {
	out := map[string]any{"id": id, "object": "model", "created": catalogStart.Unix(), "owned_by": "logos"}
	if m.minimum > 0 {
		out["max_model_len"] = m.minimum
		out["max_model_len_current_min"] = m.minimum
	}
	if m.current > 0 {
		out["max_model_len_current_max"] = m.current
	}
	if m.overall > 0 {
		out["max_model_len_overall"] = m.overall
	}
	if m.recommended && id == m.name {
		out["logos_default"] = true
	}
	return out
}

func (m catalogEntry) modelInfo(id string) document {
	info := document{}
	if m.vision != nil {
		info["supports_vision"] = *m.vision
	}
	if m.functionCalling != nil {
		info["supports_function_calling"] = *m.functionCalling
	}
	if m.minimum > 0 {
		info["max_input_tokens"] = m.minimum
	}
	return document{"model_name": id, "model_info": info}
}

// Model metadata must use the same public IDs and alias resolution as /v1/models.
func catalogList(items []catalogEntry, all []deployment, entry func(catalogEntry, string) document) document {
	data := make([]document, 0, len(items))
	for _, m := range items {
		data = append(data, entry(m, m.name))
		seen := map[string]bool{}
		for _, alias := range m.aliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if seen[key] {
				continue
			}
			seen[key] = true
			if matches := resolved(all, alias); len(matches) > 0 && matches[0].model == m.model && !strings.EqualFold(alias, m.name) {
				data = append(data, entry(m, alias))
			}
		}
	}
	return document{"object": "list", "data": data}
}

func (g *Gateway) serveCatalog(w http.ResponseWriter, r *http.Request, k gatewayKey) bool {
	path := normalizedPath(r.URL.Path)
	if !listingOrWarmup(path, r.Method) {
		return false
	}
	items, err := g.catalog(r.Context(), k.id)
	if err != nil {
		reject(w, "Model catalog unavailable", 503)
		return true
	}
	all := make([]deployment, 0, len(items))
	for _, item := range items {
		all = append(all, item.deployment)
	}
	w.Header().Set("Content-Type", "application/json")
	if path == "/v1/models" || path == "/v1/model/info" {
		for i := range items {
			g.gpuWindows.overlay(&items[i])
		}
		if path == "/v1/model/info" {
			_ = json.NewEncoder(w).Encode(catalogList(items, all, catalogEntry.modelInfo))
		} else if len(r.Header.Values("Anthropic-Version")) > 0 {
			_ = json.NewEncoder(w).Encode(anthropicCatalog(items, all, r.URL.Query()))
		} else {
			_ = json.NewEncoder(w).Encode(catalogList(items, all, catalogEntry.openAI))
		}
		return true
	}
	name := strings.TrimPrefix(path, "/v1/models/")
	warm := r.Method == http.MethodPost
	if warm {
		name = strings.TrimSuffix(name, "/warmup")
	}
	match := resolved(all, name)
	if len(match) == 0 {
		reject(w, "Model not found or access denied", 404)
		return true
	}
	for _, m := range items {
		if m.model != match[0].model {
			continue
		}
		if warm && m.local && !m.cloud {
			g.proxyLocal(w, r)
			return true
		}
		if !warm {
			g.gpuWindows.overlay(&m)
		}
		out := m.openAI(m.name)
		if warm {
			for _, field := range []string{"id", "object", "created", "owned_by", "logos_default"} {
				delete(out, field)
			}
			out["model"] = m.name
			out["status"] = "serving"
			out["hint_accepted"] = false
			w.WriteHeader(202)
		}
		_ = json.NewEncoder(w).Encode(out)
		return true
	}
	return true
}

func anthropicModelEntry(id, display string, window any) map[string]any {
	return map[string]any{"type": "model", "id": id, "display_name": display, "created_at": catalogStart.Format(time.RFC3339), "max_input_tokens": window, "max_tokens": nil, "capabilities": nil, "allowed_fallback_models": nil}
}

func anthropicCatalog(items []catalogEntry, all []deployment, query url.Values) map[string]any {
	data := make([]map[string]any, 0, len(items))
	for _, m := range items {
		id := m.name
		lower := strings.ToLower(id)
		if !strings.Contains(lower, "claude") && !strings.Contains(lower, "anthropic") {
			prefixed := "claude-" + m.name
			if match := resolved(all, prefixed); len(match) > 0 && match[0].model == m.model {
				id = prefixed
			}
		}
		display := m.description
		if display == "" {
			display = m.name
		}
		var window any
		if m.minimum > 0 {
			window = m.minimum
		} else if m.overall > 0 {
			window = m.overall
		}
		data = append(data, anthropicModelEntry(id, display, window))
		if m.recommended {
			data[len(data)-1]["logos_default"] = true
		}
		// Count the concrete id as seen so a colliding alias cannot produce a
		// duplicate id, which would make the after_id cursor below repeat it.
		seen := map[string]bool{strings.ToLower(id): true}
		for _, alias := range m.aliases {
			key := strings.ToLower(strings.TrimSpace(alias))
			if seen[key] {
				continue
			}
			seen[key] = true
			if matches := resolved(all, alias); len(matches) > 0 && matches[0].model == m.model && !strings.EqualFold(alias, m.name) {
				data = append(data, anthropicModelEntry(alias, alias, window))
			}
		}
	}
	if after := query.Get("after_id"); after != "" {
		if i := slices.IndexFunc(data, func(m map[string]any) bool { return m["id"] == after }); i >= 0 {
			data = data[i+1:]
		}
	}
	total := len(data)
	if n, err := strconv.Atoi(query.Get("limit")); err == nil {
		data = data[:min(len(data), max(1, min(n, 1000)))]
	}
	var first, last any
	if len(data) > 0 {
		first, last = data[0]["id"], data[len(data)-1]["id"]
	}
	return map[string]any{"data": data, "first_id": first, "last_id": last, "has_more": len(data) < total}
}
