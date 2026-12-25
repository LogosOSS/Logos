package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"
)

// The worker may record execution facts for an assigned session. Queue
// ownership, repository access and the inference deployment remain Core-owned.
var patchFields = []string{"model", "egress_token_hash", "environment_notes", "push_repo_slug", "checks_sha", "checks_watch"}
var transitionFields = []string{"container_id", "branch_name", "started_at", "finished_at", "exit_code", "error", "tokens_in", "tokens_out", "cost_usd", "pr_url"}
var errPatchFields = errors.New("Unsupported session update")
var errTransitionFields = errors.New("Unsupported session transition field")
var transitions = map[string][]string{
	"queued":     {"starting", "cancelled", "failed"},
	"starting":   {"running", "failed", "cancelled"},
	"running":    {"paused", "finalizing", "succeeded", "failed", "cancelled"},
	"paused":     {"running", "cancelled", "failed"},
	"finalizing": {"succeeded", "failed", "cancelled"},
	"succeeded":  {}, "failed": {}, "cancelled": {},
}

func executionFields(args map[string]any, fields []string, transition bool) (map[string]any, error) {
	data := make(map[string]any)
	for key, value := range args {
		if key == "session_id" || transition && (key == "target" || key == "expected_status" || key == "capacity_reason") {
			continue
		}
		if !slices.Contains(fields, key) {
			if transition {
				return nil, errTransitionFields
			}
			return nil, errPatchFields
		}
		if key == "started_at" || key == "finished_at" {
			raw, ok := value.(string)
			if !ok {
				return nil, errArguments
			}
			if _, err := parseWorkerTime(raw); err != nil {
				return nil, errArguments
			}
		}
		data[key] = value
	}
	return data, nil
}
func parseWorkerTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05", "2006-01-02"} {
		if ts, err := time.Parse(layout, raw); err == nil {
			return ts, nil
		}
	}
	return time.Time{}, errArguments
}

func lifecycleWrite(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	id, ok := intArg(call.arguments["session_id"])
	if !ok {
		return nil, 0, errArguments
	}
	var current string
	var cancelling bool
	err := tx.QueryRowContext(ctx, `SELECT status, starts_with(coalesce(error,''),'cancel_requested:')
		FROM agent_sessions WHERE worker_id=$1 AND id=$2 FOR UPDATE`, worker, id).Scan(&current, &cancelling)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, errNotAssigned
	}
	if err != nil {
		return nil, 0, err
	}
	if call.operation == "update_session" {
		fields, err := executionFields(call.arguments, patchFields, false)
		if err != nil {
			return nil, 0, err
		}
		data, err := json.Marshal(fields)
		if err != nil {
			return nil, 0, errArguments
		}
		_, err = tx.ExecContext(ctx, `UPDATE agent_sessions s SET
			(model,egress_token_hash,environment_notes,push_repo_slug,checks_sha,checks_watch)=
			(SELECT model,egress_token_hash,environment_notes,push_repo_slug,checks_sha,checks_watch
			FROM jsonb_populate_record(s,$1::jsonb)) WHERE s.id=$2`, string(data), id)
		return json.RawMessage("null"), 0, err
	}

	fields, err := executionFields(call.arguments, transitionFields, true)
	if err != nil {
		return nil, 0, err
	}
	target, ok := call.arguments["target"].(string)
	if _, valid := transitions[target]; !valid || !ok {
		return nil, 0, errArguments
	}
	if expected := call.arguments["expected_status"]; expected != nil {
		state, ok := expected.(string)
		if _, valid := transitions[state]; !valid || !ok {
			return nil, 0, errArguments
		}
		if state != current {
			return json.RawMessage("false"), 0, nil
		}
	}
	// A link change can request cancellation after the worker's last read.
	// Keep the workspace occupied until the worker performs cancellation.
	if !slices.Contains(transitions[current], target) || (cancelling && target != "cancelled") {
		return json.RawMessage("false"), 0, nil
	}
	reason := ""
	if v := call.arguments["capacity_reason"]; v != nil {
		var valid bool
		reason, valid = v.(string)
		if !valid {
			return nil, 0, errArguments
		}
	}
	fields["status"] = target
	data, err := json.Marshal(fields)
	if err != nil {
		return nil, 0, errArguments
	}
	_, err = tx.ExecContext(ctx, `UPDATE agent_sessions s SET
		(status,container_id,branch_name,started_at,finished_at,exit_code,error,tokens_in,tokens_out,cost_usd,pr_url)=
		(SELECT status,container_id,branch_name,started_at,finished_at,exit_code,error,tokens_in,tokens_out,cost_usd,pr_url
		FROM jsonb_populate_record(s,$1::jsonb)),
		active_since=CASE WHEN $2='running' THEN clock_timestamp() WHEN s.status='running' THEN NULL ELSE s.active_since END,
		active_seconds=CASE WHEN s.status='running' THEN s.active_seconds+
		  coalesce(greatest(0,extract(epoch FROM clock_timestamp()-s.active_since)),0) ELSE s.active_seconds END
		WHERE s.id=$3`, string(data), target, id)
	if err != nil {
		return nil, 0, err
	}
	decision := ""
	switch {
	case target == "paused":
		decision = "pause"
	case current == "paused" && target == "running":
		decision = "resume"
	case current == "paused":
		decision = "pause_end"
	}
	if decision != "" {
		if reason == "" {
			reason = "runner recovered the container state"
			if decision == "pause_end" {
				reason = "session ended while paused"
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO agent_events(session_id,ts,kind,payload) VALUES ($1,clock_timestamp(),'capacity',
			jsonb_build_object('decision',$2::text,'reason',$3::text))`, id, decision, reason)
		if err != nil {
			return nil, 0, err
		}
	}
	if terminalStatus(target) {
		return json.RawMessage("true"), id, recordCompletion(ctx, tx, id, target, fields)
	}
	if decision != "" {
		return json.RawMessage("true"), id, nil
	}
	return json.RawMessage("true"), 0, nil
}

func executeWrite(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	if call.operation == "set_agent_inference_grant" || call.operation == "clear_agent_inference_client_tag" {
		return grantMutation(ctx, tx, worker, call)
	}
	if call.operation == "rename_workspace" || call.operation == "archive_workspace" || call.operation == "set_workspace_base_branch" {
		return managedWorkspace(ctx, tx, worker, call)
	}
	if call.operation == "submit_analysis" {
		return submitAnalysis(ctx, tx, worker, call)
	}
	if call.operation == "retry_session" {
		return workerRetry(ctx, tx, worker, call)
	}
	if call.operation == "claim_session" {
		return claim(ctx, tx, worker, call.arguments)
	}
	if call.operation == "transition_session" || call.operation == "update_session" {
		return lifecycleWrite(ctx, tx, worker, call)
	}
	if call.operation == "record_memory_peaks" {
		samples, ok := call.arguments["samples"].(map[string]any)
		if !ok || len(call.arguments) != 1 {
			return nil, 0, errArguments
		}
		for _, key := range slices.Sorted(maps.Keys(samples)) {
			id, err := strconv.ParseInt(key, 10, 64)
			value, ok := intArg(samples[key])
			if err != nil || !ok {
				return nil, 0, errArguments
			}
			if _, err := tx.ExecContext(ctx, `UPDATE agent_sessions SET memory_peak_bytes=$1 WHERE id=$2 AND worker_id=$3
			AND (memory_peak_bytes IS NULL OR memory_peak_bytes<$1)`, value, id, worker); err != nil {
				return nil, 0, err
			}
		}
		return json.RawMessage("null"), 0, nil
	}
	ring, err := runMutation(ctx, tx, worker, call)
	return json.RawMessage("null"), ring, err
}

func recordActivity(ctx context.Context, tx *sql.Tx, worker string, id int64, args map[string]any) error {
	if len(args) != 5 {
		return errArguments
	}
	var values [3]*int64
	for i, name := range []string{"count", "percent", "elapsed"} {
		v, provided := args[name]
		if !provided {
			return errArguments
		}
		if v != nil {
			n, ok := intArg(v)
			if !ok {
				return errArguments
			}
			values[i] = &n
		}
	}
	v, provided := args["reported"]
	if !provided {
		return errArguments
	}
	var report *time.Time
	if v != nil {
		raw, ok := v.(string)
		if !ok {
			return errArguments
		}
		when, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return errArguments
		}
		report = &when
	}
	_, err := tx.ExecContext(ctx, `UPDATE agent_sessions SET subagent_count=greatest(subagent_count,$1::int),
 progress_percent=CASE WHEN $4::timestamptz IS NOT NULL AND (progress_reported_at IS NULL OR progress_reported_at<$4) THEN $2::int ELSE progress_percent END,
 progress_active_s=CASE WHEN $4::timestamptz IS NOT NULL AND (progress_reported_at IS NULL OR progress_reported_at<$4) THEN $3::int ELSE progress_active_s END,
 progress_reported_at=greatest(progress_reported_at,$4)
 WHERE id=$5 AND worker_id=$6 AND (($1::int IS NOT NULL AND (subagent_count IS NULL OR subagent_count<$1)) OR ($4::timestamptz IS NOT NULL AND (progress_reported_at IS NULL OR progress_reported_at<$4)))`, values[0], values[1], values[2], report, id, worker)
	return err
}
