package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
)

const workerSessionProjection = `SELECT s.id, s.workspace_id, w.name AS workspace_name, s.task, s.status, s.worker_id,
           s.model, s.inference_provider_id, s.inference_model_id, s.inference_base_url,
           s.branch_name, s.pr_url, s.created_by, s.created_at,
           s.started_at, s.finished_at, s.exit_code, s.error,
           s.container_id, s.open_pull_request, s.deploy_to_dev,
           s.screenshot_paths, s.no_push, s.trigger_kind, s.trigger_ref,
           s.reply_target, s.reaction_target,
           s.priority, s.priority_reason, s.environment_notes,
           s.repo_url, s.repo_slug, s.team_repository_id, s.verification_command, s.repo_base_branch,
           CASE WHEN s.trigger_kind = 'analysis' AND s.no_push
              AND s.trigger_ref ~ '^workflow-analysis:[0-9]+:[0-9a-f]{64}:[0-9a-f]{40}:(release|branch):[0-9]+$'
         THEN jsonb_strip_nulls(jsonb_build_object(
              'scope', split_part(s.trigger_ref, ':', 3),
              'sha', split_part(s.trigger_ref, ':', 4),
              'kind', NULLIF(split_part(s.trigger_ref, ':', 5), 'release'),
              'cycle', split_part(s.trigger_ref, ':', 6)))
    END AS workflow_analysis_target,
           s.push_repo_slug, s.memory_mb, s.memory_override_mb, s.memory_peak_bytes,
           s.subagent_count, s.progress_percent,
           s.progress_active_s, s.progress_reported_at, s.active_seconds, s.active_since,
           t.name AS team_name,
           COALESCE(s.tokens_in, 0) AS tokens_in,
           COALESCE(s.tokens_out, 0) AS tokens_out,
           COALESCE(s.cost_usd, 0) AS cost_usd,
           (SELECT COUNT(*) FROM agent_events e
             WHERE e.session_id = s.id AND e.kind = 'screenshot') AS screenshot_count
      FROM agent_sessions s
      JOIN agent_workspaces w ON w.id = s.workspace_id
      LEFT JOIN team_repositories tr ON tr.id = s.team_repository_id
      LEFT JOIN teams t ON t.id = tr.team_id`
const repositorySource = `((s.team_repository_id IS NULL AND s.repo_url IS NULL AND s.repo_slug IS NULL)
    OR (s.team_repository_id IS NOT NULL AND s.repo_slug IS NOT NULL))`
const manualJob = `s.trigger_kind IS NULL AND s.trigger_ref IS NULL AND s.reply_target IS NULL AND s.reaction_target IS NULL AND ` + repositorySource

// Only fleet assessments can have a linked configuration checkout. The
// repository URL and slug must still match, and the job must be read-only.
const advisoryJob = `((s.team_repository_id IS NULL OR (s.trigger_kind='security-fleet' AND NULLIF(s.repo_slug,'') IS NOT NULL))
    AND NULLIF(s.trigger_ref,'') IS NOT NULL AND s.reply_target IS NULL
    AND s.reaction_target IS NULL AND NOT coalesce(s.deploy_to_dev,false)
    AND coalesce(s.screenshot_paths,'[]'::jsonb)='[]'::jsonb
    AND ((s.trigger_kind IN ('security-fleet','security-analysis') AND s.no_push IS TRUE
          AND NOT coalesce(s.open_pull_request,false))
         OR (s.trigger_kind='security-fix' AND s.no_push IS FALSE AND s.open_pull_request IS TRUE))
    AND ((s.repo_slug ~ '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'
          AND split_part(s.repo_slug,'/',1) NOT IN ('.','..') AND split_part(s.repo_slug,'/',2) NOT IN ('.','..')
          AND lower(s.repo_url)=lower('https://github.com/' || s.repo_slug || '.git')) OR
         (s.trigger_kind='security-fleet' AND NULLIF(s.repo_slug,'') IS NULL AND NULLIF(s.repo_url,'') IS NULL)))`
const repositoryJobs = `(` + manualJob + `) OR ` + advisoryJob + ` OR (s.trigger_kind='analysis' AND s.no_push IS TRUE AND s.reply_target IS NULL AND s.reaction_target IS NULL) OR (s.trigger_kind IN ('issue','comment','review','review-request','takeover')
    AND NULLIF(s.trigger_ref,'') IS NOT NULL AND ` + repositorySource + `)`

// Admission and grant checks share predicates. Keep the composed SQL in
// typed constants and bind all session, worker and policy values separately.
type policyQuery string

func (q policyQuery) row(ctx context.Context, db queryRow, args ...any) *sql.Row {
	return db.QueryRowContext(ctx, string(q), args...)
}

const peekQueue policyQuery = `SELECT row_to_json(selected) FROM (SELECT s.id, s.model, s.workspace_id, s.memory_override_mb,
       s.inference_provider_id, s.inference_model_id
  FROM agent_sessions s
 WHERE s.status = 'queued'
   AND (NOT $3 OR (` + manualJob + `))
   AND (NOT $4 OR (` + repositoryJobs + `))
   AND (s.inference_provider_id IS NOT NULL OR s.inference_model_id IS NOT NULL) = $2
   AND ($1 OR s.trigger_ref IS NULL)
   AND NOT EXISTS (
         SELECT 1 FROM agent_sessions busy
          WHERE busy.workspace_id = s.workspace_id
            AND busy.status IN ('starting','running','paused','finalizing')
       )
   AND NOT EXISTS (
         SELECT 1 FROM agent_sessions same
          WHERE same.branch_name IS NOT NULL
            AND same.branch_name = s.branch_name
            AND same.id <> s.id
            AND same.status IN ('starting','running','paused','finalizing')
       )
 ORDER BY (s.trigger_ref IS NOT NULL), s.priority DESC, s.created_at
 LIMIT 1) selected`
const claimQueue policyQuery = `SELECT s.id FROM agent_sessions s
 WHERE s.id = $1
   AND s.status = 'queued'
   -- A worker can still be measuring capacity when an operator stops admission.
   -- Keep the mode stable until the assignment and its receipt commit together.
   AND EXISTS (SELECT 1 FROM agent_controls WHERE id=1 AND mode='running' FOR SHARE)
   AND (NOT $6 OR (` + manualJob + `))
   AND (NOT $7 OR (` + repositoryJobs + `))
   AND NOT EXISTS (
         SELECT 1 FROM agent_sessions busy
          WHERE busy.workspace_id = s.workspace_id
            AND busy.status IN ('starting','running','paused','finalizing')
       )
   AND NOT EXISTS (
         SELECT 1 FROM agent_sessions same
          WHERE same.branch_name IS NOT NULL
            AND same.branch_name = s.branch_name
            AND same.id <> s.id
            AND same.status IN ('starting','running','paused','finalizing')
       )
   AND (
         CAST($2 AS INTEGER) IS NULL
         OR (SELECT COUNT(*) FROM agent_sessions active
              WHERE active.status IN ('starting','running','paused','finalizing')) < CAST($2 AS INTEGER)
       )
   AND (
         CAST($3 AS BIGINT) IS NULL
         OR COALESCE((
             SELECT SUM(COALESCE(active.memory_mb, CAST($5 AS INTEGER)))
               FROM agent_sessions active
              WHERE active.status IN ('starting','running','paused','finalizing')
         ), 0) + CAST($4 AS INTEGER) <= CAST($3 AS BIGINT)
       )
   AND (
         s.trigger_ref IS NULL
         OR NOT EXISTS (
             -- Only manual work eligible for this worker can take priority.
             SELECT 1 FROM (
                 SELECT s.workspace_id, s.branch_name, s.inference_provider_id, s.inference_model_id
                   FROM agent_sessions s
                  WHERE s.status = 'queued' AND s.trigger_ref IS NULL
                    AND (NOT $7 OR (` + repositoryJobs + `))
             ) manual
              WHERE (manual.inference_provider_id IS NOT NULL
                     OR manual.inference_model_id IS NOT NULL)
                    = (s.inference_provider_id IS NOT NULL OR s.inference_model_id IS NOT NULL)
                AND NOT EXISTS (
                    SELECT 1 FROM agent_sessions busy
                     WHERE busy.status IN ('starting','running','paused','finalizing')
                       AND (busy.workspace_id = manual.workspace_id
                            OR busy.branch_name = manual.branch_name)
                )
         )
       )
 FOR UPDATE OF s SKIP LOCKED`

func optionalInt(args map[string]any, key string) (*int64, bool) {
	if args[key] == nil {
		return nil, true
	}
	value, ok := intArg(args[key])
	return &value, ok
}

var errStaleWorker = errors.New("Worker has no fresh, healthy heartbeat")

func claim(ctx context.Context, tx *sql.Tx, worker string, args map[string]any) (json.RawMessage, int64, error) {
	var ready bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM agent_worker_registry WHERE worker_id=$1
		AND ready AND last_contact>now()-interval '30 seconds')`, worker).Scan(&ready); err != nil {
		return nil, 0, err
	}
	if !ready {
		return nil, 0, errStaleWorker
	}
	for key := range args {
		if !slices.Contains([]string{"session_id", "max_active", "memory_budget_mb", "memory_mb", "legacy_default_mb", "manual_jobs_only", "repository_jobs_only"}, key) {
			return nil, 0, errArguments
		}
	}
	manual := false
	if raw, exists := args["manual_jobs_only"]; exists {
		var ok bool
		if manual, ok = boolArg(raw); !ok {
			return nil, 0, errArguments
		}
	}
	repository := false
	if raw, exists := args["repository_jobs_only"]; exists {
		var ok bool
		if repository, ok = boolArg(raw); !ok {
			return nil, 0, errArguments
		}
	}
	id, validID := intArg(args["session_id"])
	max, validMax := optionalInt(args, "max_active")
	budget, validBudget := optionalInt(args, "memory_budget_mb")
	mem, validMem := optionalInt(args, "memory_mb")
	legacy, validLegacy := optionalInt(args, "legacy_default_mb")
	if !validID || !validMax || !validBudget || !validMem || !validLegacy || budget != nil && (mem == nil || *mem == 0 || legacy == nil || *legacy == 0) {
		return nil, 0, errArguments
	}
	// The receipt lock only serializes a worker's retries. Admission also
	// protects the global memory/slot budgets and a shared branch across jobs.
	if max != nil || budget != nil {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext('logos-agent-admission'))"); err != nil {
			return nil, 0, err
		}
	}
	var branch *string
	err := tx.QueryRowContext(ctx, "SELECT branch_name FROM agent_sessions WHERE id=$1", id).Scan(&branch)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("null"), 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if branch != nil {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext('logos-agent-branch:' || $1))", *branch); err != nil {
			return nil, 0, err
		}
	}
	var chosen int64
	err = claimQueue.row(ctx, tx, id, max, budget, mem, legacy, manual, repository).Scan(&chosen)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("null"), 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE agent_sessions SET status='starting',worker_id=$1,memory_mb=coalesce($2::integer,memory_mb) WHERE id=$3", worker, mem, chosen); err != nil {
		return nil, 0, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO agent_events(session_id,kind,payload) SELECT $1,'log',
		jsonb_build_object('lines',jsonb_build_array(format('Assigned to worker %s. Last contact %s UTC.',worker_id,
		to_char(last_contact AT TIME ZONE 'UTC','YYYY-MM-DD HH24:MI:SS')))) FROM agent_worker_registry WHERE worker_id=$2`, chosen, worker); err != nil {
		return nil, 0, err
	}
	var data json.RawMessage
	const selectedWorkerSession policyQuery = "SELECT row_to_json(s) FROM (" + workerSessionProjection + " WHERE s.id=$1) s"
	err = selectedWorkerSession.row(ctx, tx, chosen).Scan(&data)
	return data, chosen, err
}

func (d database) peek(ctx context.Context, args map[string]any) (json.RawMessage, error) {
	triggered, remote, manual, repository := true, false, false, false
	for key, value := range args {
		flag, ok := boolArg(value)
		if !ok {
			return nil, errArguments
		}
		switch key {
		case "include_triggered":
			triggered = flag
		case "remote":
			remote = flag
		case "manual_jobs_only":
			manual = flag
		case "repository_jobs_only":
			repository = flag
		default:
			return nil, errArguments
		}
	}
	var row json.RawMessage
	err := peekQueue.row(ctx, d, triggered, remote, manual, repository).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("null"), nil
	}
	return row, err
}
