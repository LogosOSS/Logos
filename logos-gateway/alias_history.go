package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// Resolve the live binding, its grants and the audit page in one database snapshot.
// A restored alias can reuse an ID. Its assignment event starts a new history.
const aliasHistorySQL = `WITH visible AS MATERIALIZED (
    SELECT DISTINCT model_id FROM allowed_key_model_deployments WHERE api_key_id = $1
), binding AS (
    SELECT a.id, a.alias, m.name FROM model_aliases a JOIN models m ON m.id = a.model_id
    JOIN visible v ON v.model_id = a.model_id WHERE lower(a.alias) = lower($2)
), changes AS (
    SELECT l.id, l.occurred_at, l.action,
           CASE WHEN old.model_id IS NOT NULL THEN l.before_state->>'model_name' END AS previous_model,
           CASE WHEN new.model_id IS NOT NULL THEN l.after_state->>'model_name' END AS model
    FROM binding b JOIN audit_log l ON l.target_type = 'model_alias' AND l.target_id = b.id::text
    LEFT JOIN visible old ON old.model_id = (l.before_state->>'model_id')::integer
    LEFT JOIN visible new ON new.model_id = (l.after_state->>'model_id')::integer
    WHERE l.action IN ('model.alias_moved', 'model.alias_assigned')
      AND ($3::bigint IS NULL OR l.id < $3)
      AND l.id >= coalesce((SELECT max(a.id) FROM audit_log a WHERE a.target_type = 'model_alias'
          AND a.target_id = b.id::text AND a.action = 'model.alias_assigned'), 0)
    ORDER BY l.id DESC LIMIT 50
)
SELECT json_build_object('alias', b.alias, 'current_model', b.name,
    'changes', coalesce((SELECT json_agg(c ORDER BY c.id DESC) FROM changes c), '[]'::json))
FROM binding b`

func (g *Gateway) aliasHistory(w http.ResponseWriter, r *http.Request, k gatewayKey) {
	query := r.URL.Query()
	alias := strings.TrimSpace(query.Get("alias"))
	if alias == "" {
		reject(w, "alias is required", http.StatusBadRequest)
		return
	}
	var before *int64
	if query.Has("before_id") {
		id, err := strconv.ParseInt(query.Get("before_id"), 10, 64)
		if err != nil || id < 1 {
			reject(w, "before_id must be a positive integer", http.StatusBadRequest)
			return
		}
		before = &id
	}
	var page json.RawMessage
	err := g.db.QueryRowContext(r.Context(), aliasHistorySQL, k.id, alias, before).Scan(&page)
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, "Alias not found or access denied", http.StatusNotFound)
		return
	}
	if err != nil {
		reject(w, "Alias history unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(page)
}
