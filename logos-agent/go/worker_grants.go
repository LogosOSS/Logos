package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

type queryRow interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Validate both the current provider deployment and the team repository's
// live privacy grant. This query never returns a provider API key.
func assignedPin(ctx context.Context, conn queryRow, worker string, id int64) (bool, error) {
	var base *string
	err := conn.QueryRowContext(ctx, `SELECT (SELECT options.url FROM (
		`+cloudCatalogSQL+`) options(pid,provider_name,mid,model,url)
		WHERE options.pid=s.inference_provider_id AND options.mid=s.inference_model_id AND options.model=s.model AND options.url=s.inference_base_url
		AND ((s.team_repository_id IS NULL AND s.repo_slug IS NULL AND s.trigger_kind IS DISTINCT FROM 'analysis') OR EXISTS(
			SELECT 1 FROM team_repositories tr JOIN team_privacy_providers allowed ON tr.team_id=allowed.team_id AND allowed.provider_id=options.pid
			WHERE tr.id=s.team_repository_id AND lower(tr.repo_slug)=lower(s.repo_slug)
			AND CASE WHEN s.trigger_kind='analysis' THEN s.no_push AND EXISTS(
				SELECT 1 FROM ai_workflow_analyses a WHERE a.agent_session_id=s.id AND a.team_repository_id=tr.id AND a.team_id=tr.team_id
				AND (tr.automatic_workflow_analysis OR NOT(a.automatically_queued OR coalesce(s.created_by='logos-agent (analysis)',false))))
				ELSE tr.agent_enabled END)))
		FROM agent_sessions s WHERE s.worker_id=$1 AND s.id=$2`, worker, id).Scan(&base)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errNotAssigned
	}
	return err == nil && base != nil && remoteConfigured() && validProviderURL(*base), err
}
func grantMutation(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	args := call.arguments
	id, ok := intArg(args["session_id"])
	if !ok {
		return nil, 0, errArguments
	}
	if call.operation == "clear_agent_inference_client_tag" {
		if len(args) != 1 {
			return nil, 0, errArguments
		}
		res, err := tx.ExecContext(ctx, "UPDATE agent_sessions SET inference_client_tag=NULL WHERE id=$1 AND worker_id=$2", id, worker)
		if err != nil {
			return nil, 0, err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			return nil, 0, errNotAssigned
		}
		return json.RawMessage("null"), 0, err
	}
	digest, ok := args["digest"].(string)
	if !ok || len(args) != 2 {
		return nil, 0, errArguments
	}
	permitted, err := assignedPin(ctx, tx, worker, id)
	if err != nil || !permitted {
		return json.RawMessage("false"), 0, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE agent_sessions SET inference_grant_hash=$1,inference_client_tag=NULL WHERE id=$2 AND worker_id=$3 AND status='starting'
		AND NOT starts_with(coalesce(error,''),'cancel_requested:') AND inference_provider_id IS NOT NULL AND inference_model_id IS NOT NULL AND inference_base_url IS NOT NULL`, digest, id, worker)
	if err != nil {
		return nil, 0, err
	}
	n, err := res.RowsAffected()
	if n != 0 {
		return json.RawMessage("true"), 0, err
	}
	return json.RawMessage("false"), 0, err
}
