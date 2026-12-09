package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

var recoveryReads = map[string]bool{"analysis_checkout_key": true, "fleet_configuration_key": true, "sessions_owing_a_replacement": true, "assigned_pin_permitted": true, "get_session": true, "sessions_in_status": true, "sessions_awaiting_checks": true, "sandbox_permissions": true, "disposable_workspaces": true, "published_checkout_fork": true}

func (d database) recoveryRead(ctx context.Context, worker, op string, args map[string]any) (json.RawMessage, error) {
	var stmt string
	var values []any
	var missing error
	switch op {
	case "analysis_checkout_key", "fleet_configuration_key":
		id, ok := intArg(args["session_id"])
		if !ok || len(args) != 1 {
			return nil, errArguments
		}
		return d.checkoutKey(ctx, worker, id, op == "fleet_configuration_key")
	case "assigned_pin_permitted":
		id, ok := intArg(args["session_id"])
		if !ok || len(args) != 1 {
			return nil, errArguments
		}
		permitted, err := assignedPin(ctx, d, worker, id)
		if err != nil {
			return nil, err
		}
		return json.Marshal(permitted)
	case "get_session":
		id, ok := intArg(args["session_id"])
		if !ok || len(args) > 2 {
			return nil, errArguments
		}
		pauses := false
		if len(args) == 2 {
			pauses, ok = boolArg(args["include_pauses"])
			if !ok {
				return nil, errArguments
			}
		}
		filter := workerSessionProjection + " WHERE s.id=$1 AND s.worker_id=$2"
		stmt = "SELECT row_to_json(selected) FROM (" + filter + ") selected"
		if pauses {
			stmt = "WITH selected AS MATERIALIZED (" + filter + ")" + pauseBoundaries + `
			SELECT to_jsonb(s) || jsonb_build_object('paused_seconds',coalesce(timing.paused_seconds,0)::double precision,
			'paused_since',CASE WHEN s.status='paused' THEN timing.paused_since END) FROM selected s LEFT JOIN timing ON timing.session_id=s.id`
		}
		values = []any{id, worker}
		missing = errNotAssigned
	case "sessions_in_status":
		status, ok := args["status"].(string)
		if _, valid := transitions[status]; !ok || !valid || len(args) != 1 {
			return nil, errArguments
		}
		stmt = "SELECT coalesce(json_agg(s),'[]') FROM (" + workerSessionProjection + " WHERE s.status=$1 AND s.worker_id=$2 ORDER BY s.started_at) s"
		values = []any{status, worker}
	case "sessions_owing_a_replacement":
		bound, ok := intArg(args["max_attempts"])
		raw, valid := args["since"].(string)
		if !ok || !valid || len(args) != 2 {
			return nil, errArguments
		}
		since, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return nil, errArguments
		}
		stmt = `SELECT coalesce(json_agg(r),'[]') FROM (SELECT s.id,s.workspace_id,s.task,s.model,s.branch_name,s.trigger_kind,s.trigger_ref,s.reply_target,s.reaction_target,
  s.priority,s.priority_reason,s.open_pull_request,s.error,s.finished_at,s.repo_url,s.repo_slug,s.team_repository_id,s.verification_command,s.repo_base_branch,s.no_push,
  CASE WHEN s.trigger_kind='analysis' AND s.no_push AND s.trigger_ref ~ '^workflow-analysis:[0-9]+:[0-9a-f]{64}:[0-9a-f]{40}:(release|branch):[0-9]+$'
  THEN jsonb_strip_nulls(jsonb_build_object('scope',split_part(s.trigger_ref,':',3),'sha',split_part(s.trigger_ref,':',4),'kind',nullif(split_part(s.trigger_ref,':',5),'release'),'cycle',split_part(s.trigger_ref,':',6))) END AS workflow_analysis_target
  FROM agent_sessions s WHERE s.worker_id=$1 AND s.status='failed' AND coalesce(s.trigger_ref,'')<>'' AND coalesce(s.trigger_kind,'') NOT IN ('security-analysis','security-fix','security-fleet')
  AND (s.trigger_kind IS DISTINCT FROM 'analysis' OR EXISTS(SELECT 1 FROM team_repositories tr WHERE tr.id=s.team_repository_id AND
  (tr.automatic_workflow_analysis OR NOT(s.created_by='logos-agent (analysis)' OR EXISTS(SELECT 1 FROM ai_workflow_analyses a WHERE a.agent_session_id=s.id AND a.team_repository_id=s.team_repository_id AND a.automatically_queued)))))
  AND s.finished_at>$2 AND NOT EXISTS(SELECT 1 FROM agent_sessions newer WHERE newer.trigger_ref=s.trigger_ref AND newer.id>s.id)
  AND (SELECT count(*) FROM agent_sessions tried WHERE tried.trigger_ref=s.trigger_ref)<$3 ORDER BY s.id) r`
		values = []any{worker, since, bound}
	case "sessions_awaiting_checks":
		if len(args) != 0 {
			return nil, errArguments
		}
		stmt = `SELECT coalesce(json_agg(r),'[]') FROM (SELECT id,workspace_id,task,model,branch_name,checks_sha,trigger_kind,trigger_ref,
		reply_target,reaction_target,priority,priority_reason,open_pull_request,finished_at,repo_url,repo_slug,team_repository_id,verification_command,
		repo_base_branch,no_push FROM agent_sessions WHERE checks_watch='pending' AND worker_id=$1 ORDER BY id) r`
		values = []any{worker}
	case "sandbox_permissions":
		rawID, hasID := args["link_id"]
		rawSlug, hasSlug := args["repo_slug"]
		slug, ok := rawSlug.(string)
		id, valid := optionalInt(args, "link_id")
		if !hasID || !hasSlug || len(args) != 2 || !valid || rawSlug != nil && !ok {
			return nil, errArguments
		}
		const closed = `{"agent_egress_hosts":[],"agent_egress_unrestricted":false,"agent_may_comment":false}`
		if rawID == nil || slug == "" {
			return json.RawMessage(closed), nil
		}
		stmt = `SELECT coalesce((SELECT jsonb_build_object('agent_egress_hosts',coalesce(tr.agent_egress_hosts,'[]'::jsonb),
			'agent_egress_unrestricted',coalesce(tr.agent_egress_unrestricted,false),'agent_may_comment',coalesce(tr.agent_may_comment,false))
			FROM team_repositories tr WHERE tr.id=$1 AND tr.agent_enabled AND lower(tr.repo_slug)=lower($2)
			AND EXISTS(SELECT 1 FROM agent_sessions s WHERE s.team_repository_id=tr.id AND lower(s.repo_slug)=lower(tr.repo_slug)
			AND s.worker_id=$3 AND s.status IN ('starting','running','paused','finalizing'))),'` + closed + `'::jsonb)`
		values = []any{id, slug, worker}
	case "published_checkout_fork":
		id, ok := intArg(args["workspace_id"])
		slug, sok := args["repo_slug"].(string)
		branch, bok := args["branch"].(string)
		if !ok || !sok || !bok || len(args) < 3 || len(args) > 4 {
			return nil, errArguments
		}
		receipt := false
		if len(args) == 4 {
			receipt, ok = boolArg(args["has_publication_receipt"])
			if !ok {
				return nil, errArguments
			}
		}
		stmt = `SELECT coalesce((SELECT to_json(push_repo_slug) FROM agent_sessions WHERE workspace_id=$1 AND lower(repo_slug)=lower($2)
			AND branch_name=$3 AND no_push IS FALSE AND (status='succeeded' OR ($4 AND status='failed'))
			ORDER BY finished_at DESC NULLS LAST,id DESC LIMIT 1),'null')
			WHERE EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND worker_id=$5)`
		values = []any{id, slug, branch, receipt, worker}
		missing = errWorkspaceOwner
	case "disposable_workspaces":
		raw, ok := args["idle_before"].(string)
		cutoff, err := parseWorkerTime(raw)
		if !ok || err != nil || len(args) != 1 {
			return nil, errArguments
		}
		stmt = `SELECT coalesce(json_agg(r),'[]') FROM (SELECT w.id,w.name,w.volume_name,w.base_branch,
			(SELECT s.repo_slug FROM agent_sessions s WHERE s.workspace_id=w.id ORDER BY s.id DESC LIMIT 1) AS repo_slug,
			(SELECT s.push_repo_slug FROM agent_sessions s WHERE s.workspace_id=w.id ORDER BY s.id DESC LIMIT 1) AS push_repo_slug
			FROM agent_workspaces w WHERE w.ephemeral AND w.archived_at IS NULL
			AND EXISTS(SELECT 1 FROM agent_sessions s WHERE s.workspace_id=w.id AND s.worker_id=$1)
			AND NOT EXISTS(SELECT 1 FROM agent_sessions s WHERE s.workspace_id=w.id AND s.status IN ('queued','starting','running','paused','finalizing'))
			AND coalesce((SELECT max(s.finished_at) FROM agent_sessions s WHERE s.workspace_id=w.id),w.created_at)<$2 ORDER BY w.id) r`
		values = []any{worker, cutoff}
	default:
		return nil, errArguments
	}
	var raw json.RawMessage
	err := d.QueryRowContext(ctx, stmt, values...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) && missing != nil {
		return nil, missing
	}
	return raw, err
}

func managedWorkspace(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	args := call.arguments
	id, ok := intArg(args["workspace_id"])
	if !ok {
		return nil, 0, errArguments
	}
	var owns bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND worker_id=$2)", id, worker).Scan(&owns); err != nil {
		return nil, 0, err
	}
	if !owns {
		return nil, 0, errWorkspaceOwner
	}
	if call.operation == "rename_workspace" {
		name, ok := args["name"].(string)
		if !ok || len(args) != 2 {
			return nil, 0, errArguments
		}
		result, err := tx.ExecContext(ctx, `UPDATE agent_workspaces w SET name=$2 WHERE id=$1 AND w.name<>$2
			AND NOT EXISTS (SELECT FROM agent_workspaces other WHERE other.name=$2 AND other.id<>w.id)`, id, name)
		if err != nil {
			return nil, 0, err
		}
		count, err := result.RowsAffected()
		if count > 0 {
			return json.RawMessage("true"), 0, err
		}
		return json.RawMessage("false"), 0, err
	}
	if call.operation == "set_workspace_base_branch" {
		branch, ok := args["base_branch"].(string)
		if !ok || len(args) != 2 {
			return nil, 0, errArguments
		}
		_, err := tx.ExecContext(ctx, "UPDATE agent_workspaces SET base_branch=$1 WHERE id=$2", branch, id)
		return json.RawMessage("null"), 0, err
	}
	for key := range args {
		if !slices.Contains([]string{"workspace_id", "expected_volume"}, key) {
			return nil, 0, errArguments
		}
	}
	var expected *string
	if raw := args["expected_volume"]; raw != nil {
		value, ok := raw.(string)
		if !ok {
			return nil, 0, errArguments
		}
		expected = &value
	}
	var name, volume string
	err := tx.QueryRowContext(ctx, `SELECT name,volume_name FROM agent_workspaces WHERE id=$1 AND ephemeral AND archived_at IS NULL
		AND ($2::text IS NULL OR volume_name=$2) FOR UPDATE`, id, expected).Scan(&name, &volume)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("false"), 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var occupied bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1
		AND status IN ('queued','starting','running','paused','finalizing'))`, id).Scan(&occupied); err != nil {
		return nil, 0, err
	}
	if occupied {
		return json.RawMessage("false"), 0, nil
	}
	if err := queueCleanup(ctx, tx, name, volume); err != nil {
		return nil, 0, err
	}
	_, err = tx.ExecContext(ctx, "UPDATE agent_workspaces SET archived_at=now(),volume_name=$1 WHERE id=$2", freshVolume(), id)
	return json.RawMessage("true"), 0, err
}
