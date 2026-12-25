package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

const pauseBoundaries = `, boundaries AS (
 SELECT e.session_id,e.ts,e.payload->>'decision' AS decision,
   lead(e.ts) OVER shifts AS next_ts,lead(e.payload->>'decision') OVER shifts AS next_decision
 FROM agent_events e WHERE e.session_id=ANY(ARRAY(SELECT id FROM selected))
 AND e.kind='capacity' AND e.payload->>'decision' IN ('pause','resume','pause_end')
 WINDOW shifts AS (PARTITION BY e.session_id ORDER BY e.id)
), timing AS (
 SELECT session_id,sum(greatest(0,extract(epoch FROM next_ts-ts)))
   FILTER (WHERE decision='pause' AND next_decision IN ('resume','pause_end')) AS paused_seconds,
   max(ts) FILTER (WHERE decision='pause' AND next_decision IS NULL) AS paused_since
 FROM boundaries GROUP BY session_id
)`

// Select the limited page before reading pause boundaries. Only fields in the
// operator's SessionSummary belong in this projection.
const sessionSummaries = `
WITH selected AS MATERIALIZED (
 SELECT s.id,s.workspace_id,w.name AS workspace_name,s.worker_id,s.task,s.status,s.model,
   s.inference_provider_id,s.inference_model_id,s.branch_name,s.pr_url,s.created_by,s.created_at,
   s.started_at,s.finished_at,s.exit_code,s.error,coalesce(s.tokens_in,0) AS tokens_in,
   coalesce(s.tokens_out,0) AS tokens_out,coalesce(s.cost_usd,0)::double precision AS cost_usd,
   s.memory_mb,s.memory_override_mb,s.memory_peak_bytes,s.subagent_count,s.progress_percent,
   s.progress_active_s,s.progress_reported_at,s.active_seconds,s.active_since,s.trigger_kind,
   s.trigger_ref,s.trigger_title,s.repo_slug,t.name AS team_name,s.priority,s.priority_reason,s.environment_notes,
   (SELECT count(*) FROM agent_events e WHERE e.session_id=s.id AND e.kind='screenshot') AS screenshot_count
 FROM agent_sessions s JOIN agent_workspaces w ON w.id=s.workspace_id
 LEFT JOIN team_repositories tr ON tr.id=s.team_repository_id LEFT JOIN teams t ON t.id=tr.team_id
 WHERE ($1::bigint IS NULL OR s.id=$1) AND ($2::text='' OR s.status=$2) AND ($3::bigint IS NULL OR s.workspace_id=$3)
 ORDER BY (s.status NOT IN ('queued','succeeded','failed','cancelled')) DESC, s.created_at DESC LIMIT $4
)` + pauseBoundaries + `
SELECT to_jsonb(s) || jsonb_build_object(
   'paused_seconds',coalesce(timing.paused_seconds,0)::double precision,
   'paused_since',CASE WHEN s.status='paused' THEN timing.paused_since END,
   'memory_current_bytes',m.live,
   'memory_peak_bytes',CASE WHEN m.live IS NULL THEN s.memory_peak_bytes ELSE greatest(m.live,coalesce(s.memory_peak_bytes,0)) END)
FROM selected s LEFT JOIN timing ON timing.session_id=s.id
LEFT JOIN agent_worker_registry r ON r.worker_id=s.worker_id AND r.ready AND r.last_contact>now()-interval '30 seconds'
 AND s.status NOT IN ('succeeded','failed','cancelled')
CROSS JOIN LATERAL (SELECT (r.resources->'memory'->>(s.id::text))::bigint AS live) m
ORDER BY s.created_at DESC`

func (d database) summaries(ctx context.Context, id *int64, status string, workspace *int64, limit int64) ([]json.RawMessage, error) {
	rows, err := d.QueryContext(ctx, sessionSummaries, id, status, workspace, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []json.RawMessage{}
	for rows.Next() {
		var raw json.RawMessage
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		result = append(result, raw)
	}
	return result, rows.Err()
}
func (a *agentAPI) sessionList(w http.ResponseWriter, r *http.Request, id *int64) {
	var workspace *int64
	limit := int64(1)
	status := ""
	if id == nil {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET, POST")
			reject(w, 405, "Method Not Allowed")
			return
		}
		if _, ok := a.requireOperator(w, r); !ok {
			return
		}
		var valid bool
		limit, valid = boundedQuery(r, "limit", 100, 1, 500)
		if !valid {
			reject(w, 422, "Invalid session limit")
			return
		}
		q := r.URL.Query()
		if raw, ok := q["workspace_id"]; ok {
			value, err := strconv.ParseInt(raw[len(raw)-1], 10, 64)
			if err != nil {
				reject(w, 422, "Invalid workspace ID")
				return
			}
			workspace = &value
		}
		status = q.Get("status")
	}
	rows, err := a.store.summaries(r.Context(), id, status, workspace, limit)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if id != nil {
		if len(rows) == 0 {
			reject(w, 404, "Session not found")
			return
		}
		respond(w, 200, rows[0])
		return
	}
	respond(w, 200, rows)
}

// The cancellation event and the queued-to-cancelled transition are durable
// together. A concurrent worker claim wins via the existing row lock, and the
// caller then contacts the freshly assigned worker.
func (d database) cancelQueued(ctx context.Context, id int64) (bool, error) {
	var cancelled bool
	err := d.QueryRowContext(ctx, `WITH cancelled AS (
		UPDATE agent_sessions SET status='cancelled',finished_at=now() WHERE id=$1 AND status='queued' RETURNING id
	), logged AS (
		INSERT INTO agent_events(session_id,kind,payload) SELECT id,'status','{"status":"cancelled"}'::jsonb FROM cancelled
	) SELECT EXISTS(SELECT 1 FROM cancelled)`, id).Scan(&cancelled)
	return cancelled, err
}

func (a *agentAPI) cancelSession(w http.ResponseWriter, r *http.Request, id int64, s sessionRef) {
	ctx := r.Context()
	if s.Status == "queued" {
		cancelled, err := a.store.cancelQueued(ctx, id)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		if cancelled {
			a.watchers.notify(id)
			respond(w, 200, map[string]bool{"cancelled": true})
			return
		}
	}
	s, err := a.store.session(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		s.Status = "unavailable"
	} else if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if s.Owner != "" && s.Status != "failed" && s.Status != "cancelled" && s.Status != "succeeded" {
		ready, err := a.store.workerReady(ctx, s.Owner)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		if !ready {
			reject(w, 503, "The assigned agent worker is unavailable")
			return
		}
		reply, err := a.commands.call(ctx, s.Owner, "cancel", map[string]any{"session_id": id})
		if err != nil {
			reject(w, 503, err.Error())
			return
		}
		if reply.status != 200 {
			reject(w, reply.status, "Worker data unavailable")
			return
		}
		var cancelled bool
		if json.Unmarshal(reply.data, &cancelled) != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		if cancelled {
			respond(w, 200, map[string]bool{"cancelled": true})
			return
		}
	}
	reject(w, 409, "Session is "+s.Status+" and cannot be cancelled")
}
