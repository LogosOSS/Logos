package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Active worker credentials authorize the common scheduler settings. Session
// and workspace reads additionally need a row bound to this installation.
type readOperation struct {
	fields []string
	query  string
}

var workerReads = map[string]readOperation{
	"agent_key_id": {nil, "SELECT to_json(id) FROM api_keys WHERE internal_service='agent' AND is_active"},
	"reachable_deployments": {nil, `SELECT coalesce(json_agg(r),'[]') FROM (
		SELECT m.id AS model_id,m.name AS model_name,p.id AS provider_id,p.provider_type,
		(SELECT string_agg(a.alias,',' ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id) AS aliases
		FROM models m JOIN model_provider mp ON mp.model_id=m.id JOIN providers p ON p.id=mp.provider_id
		WHERE p.provider_type='logosnode' AND NOT p.reserved AND EXISTS(SELECT 1 FROM api_keys WHERE internal_service='agent' AND is_active)
		ORDER BY m.name,p.id) r`},
	"get_controls":                {nil, `SELECT row_to_json(r) FROM (SELECT mode,mode_reason,max_parallel,session_memory_mb,comments_scanned_at,updated_by,updated_at FROM agent_controls WHERE id=1) r`},
	"get_instructions":            {nil, `SELECT row_to_json(r) FROM (SELECT house_rules,environment_notes,updated_by,updated_at FROM agent_instructions WHERE id=1) r`},
	"has_waiting_remote_sessions": {nil, "SELECT to_json(EXISTS(SELECT 1 FROM agent_sessions WHERE status IN ('queued','paused') AND inference_provider_id IS NOT NULL))"},
	"reserved_memory_mb":          {[]string{"default_mb"}, "SELECT to_json(coalesce(sum(coalesce(memory_mb,$1)),0)) FROM agent_sessions WHERE status IN ('starting','running','paused','finalizing')"},
	"attempts_for_trigger":        {[]string{"ref"}, "SELECT to_json(count(*)) FROM agent_sessions WHERE trigger_ref=$1 AND $1<>''"},
	"session_is_starting":         {[]string{"session_id"}, "SELECT to_json(status='starting') FROM agent_sessions WHERE id=$1 AND worker_id=$2"},
	"session_memory_mb":           {[]string{"session_id"}, "SELECT coalesce(to_json(nullif(memory_mb,0)),'null') FROM agent_sessions WHERE id=$1 AND worker_id=$2"},
	"get_workspace": {[]string{"workspace_id"}, `SELECT coalesce((SELECT row_to_json(w) FROM agent_workspaces w WHERE w.id=$1),'null')
		WHERE EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND worker_id=$2)`},
	"last_session_branch": {[]string{"workspace_id", "before_session_id"}, `SELECT coalesce((SELECT to_json(branch_name) FROM agent_sessions
		WHERE workspace_id=$1 AND id<$2 AND branch_name IS NOT NULL ORDER BY id DESC LIMIT 1),'null')
		WHERE EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND worker_id=$3)`},
	"sessions_owing_a_reply": {[]string{"max_attempts"}, `SELECT coalesce(json_agg(r),'[]') FROM (
		SELECT id,reply_target,reply_attempts FROM agent_sessions WHERE reply_target IS NOT NULL AND worker_id=$2 AND reply_posted_at IS NULL
		AND reply_attempts<$1 AND status IN ('succeeded','failed','cancelled') ORDER BY id LIMIT 20) r`},
}
var errWorkspaceOwner = errors.New("Workspace is not assigned to this worker")

func (d database) workerRead(ctx context.Context, worker, op string, args map[string]any) (json.RawMessage, error) {
	if recoveryReads[op] {
		return d.recoveryRead(ctx, worker, op, args)
	}
	if op == "next_queued_session" {
		return d.peek(ctx, args)
	}
	spec, ok := workerReads[op]
	if !ok || len(args) != len(spec.fields) {
		return nil, errArguments
	}
	values := make([]any, 0, len(args)+1)
	for _, field := range spec.fields {
		v, ok := args[field]
		if !ok {
			return nil, errArguments
		}
		if field == "ref" {
			s, ok := v.(string)
			if !ok {
				return nil, errArguments
			}
			values = append(values, s)
		} else {
			i, ok := intArg(v)
			if !ok {
				return nil, errArguments
			}
			values = append(values, i)
		}
	}
	_, session := args["session_id"]
	_, workspace := args["workspace_id"]
	if session || workspace || op == "sessions_owing_a_reply" {
		values = append(values, worker)
	}
	var data json.RawMessage
	err := d.QueryRowContext(ctx, spec.query, values...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		switch {
		case session:
			return nil, errNotAssigned
		case workspace:
			return nil, errWorkspaceOwner
		default:
			return json.RawMessage("null"), nil
		}
	}
	return data, err
}

func (a *agentAPI) readRPC(w http.ResponseWriter, r *http.Request, worker, op string) {
	var args map[string]any
	decoder := json.NewDecoder(r.Body)
	decoder.UseNumber()
	if err := decoder.Decode(&args); err != nil || args == nil || decoder.Decode(new(any)) != io.EOF {
		reject(w, 422, errArguments.Error())
		return
	}
	value, err := a.store.workerRead(r.Context(), worker, op, args)
	switch err {
	case nil:
		if op == "analysis_checkout_key" {
			w.Header().Set("Cache-Control", "no-store")
		}
		respond(w, 200, value)
	case errArguments:
		reject(w, 422, err.Error())
	case errNotAssigned, errWorkspaceOwner:
		reject(w, 404, err.Error())
	default:
		http.Error(w, "Internal Server Error", 500)
	}
}
