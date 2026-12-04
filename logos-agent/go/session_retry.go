package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type retryParent struct {
	ID, Workspace                                    int64
	Status, Owner, Kind, Ref, Branch, PR, Base, Slug string
	Team, Memory                                     *int64
	Private                                          bool
}

func retrySource(ctx context.Context, tx *sql.Tx, id int64, worker string) (retryParent, error) {
	var p retryParent
	// Each worker observes its own parent and holds that lock until the successor and receipt commit.
	err := tx.QueryRowContext(ctx, `SELECT id,workspace_id,status,coalesce(worker_id,''),coalesce(trigger_kind,''),coalesce(trigger_ref,''),coalesce(branch_name,''),coalesce(pr_url,''),coalesce(repo_base_branch,'main'),coalesce(repo_slug,''),team_repository_id,memory_override_mb,coalesce(no_push,false) FROM agent_sessions WHERE id=$1 AND ($2='' OR worker_id=$2) FOR UPDATE`, id, worker).Scan(&p.ID, &p.Workspace, &p.Status, &p.Owner, &p.Kind, &p.Ref, &p.Branch, &p.PR, &p.Base, &p.Slug, &p.Team, &p.Memory, &p.Private)
	return p, err
}

var analysisRef = regexp.MustCompile(`^workflow-analysis:[0-9]+:([0-9a-f]{64}):([0-9a-f]{40}):(release|branch):([0-9]+)$`)

func retryAnalysis(ctx context.Context, tx *sql.Tx, p retryParent, fromWorker bool) (int64, bool, error) {
	var team int64
	var enabled bool
	var slug, branch string
	var paths []byte
	err := tx.QueryRowContext(ctx, `SELECT team_id,automatic_workflow_analysis,lower(repo_slug),coalesce(nullif(branch,''),'main'),coalesce(to_jsonb(paths),'[]') FROM team_repositories WHERE id=$1 FOR UPDATE`, p.Team).Scan(&team, &enabled, &slug, &branch, &paths)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, sessionRejection{409, "the repository link was removed"}
	}
	if err != nil {
		return 0, false, err
	}
	auto := false
	if fromWorker {
		err = tx.QueryRowContext(ctx, `SELECT coalesce(s.created_by='logos-agent (analysis)',false) OR EXISTS(SELECT 1 FROM ai_workflow_analyses a WHERE a.agent_session_id=s.id AND a.team_repository_id=s.team_repository_id AND a.automatically_queued) FROM agent_sessions s WHERE s.id=$1`, p.ID).Scan(&auto)
		if err != nil {
			return 0, false, err
		}
		if auto && !enabled {
			return 0, false, sessionRejection{409, "automatic workflow analysis is disabled"}
		}
	}
	ref := analysisRef.FindStringSubmatch(p.Ref)
	if p.Private && ref != nil {
		digest, err := scopeDigest(slug, branch, paths)
		if err != nil {
			return 0, false, err
		}
		if digest != ref[1] {
			return 0, false, sessionRejection{409, "the workflow analysis scope changed"}
		}
		if auto {
			if err := validateAnalysisCycle(ctx, tx, *p.Team, ref); err != nil {
				return 0, false, err
			}
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE ai_workflow_analyses SET status='failed',finished_at=now(),error=coalesce(error,'agent session ended without ingest') WHERE agent_session_id=$1 AND team_repository_id=$2 AND status IN ('queued','running')", p.ID, p.Team)
	return team, auto, err
}
func copyAttempt(ctx context.Context, tx *sql.Tx, p retryParent, actor, note string, fromWorker bool) (int64, error) {
	var team int64
	var auto bool
	var err error
	if p.Kind == "analysis" {
		team, auto, err = retryAnalysis(ctx, tx, p, fromWorker)
		if err != nil {
			return 0, err
		}
	}
	base := p.Base
	if base == "" {
		base = "main"
	}
	if p.Branch != "" && (p.PR != "" || !strings.HasPrefix(p.Branch, setting("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/"))) {
		base = p.Branch
	}
	if err := lockWorkspaceTarget(ctx, tx, p.Workspace, p.Slug, base); err != nil {
		return 0, err
	}
	var id int64
	// Copy only the task and its immutable policy. Completion/artifact/usage and
	// per-attempt grants always belong to their original attempt.
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_sessions(workspace_id,task,model,status,created_by,open_pull_request,deploy_to_dev,screenshot_paths,no_push,trigger_kind,trigger_ref,branch_name,reply_target,reaction_target,priority,priority_reason,repo_url,repo_slug,team_repository_id,verification_command,repo_base_branch,memory_override_mb,inference_provider_id,inference_model_id,inference_base_url)
 SELECT workspace_id,CASE WHEN $3='' THEN task ELSE $3||E'\n\n'||task END,model,'queued',$2,coalesce(open_pull_request,false),false,'[]',coalesce(no_push,false),trigger_kind,trigger_ref,branch_name,reply_target,reaction_target,coalesce(nullif(priority,0),50),priority_reason,repo_url,repo_slug,team_repository_id,verification_command,repo_base_branch,memory_override_mb,inference_provider_id,inference_model_id,inference_base_url FROM agent_sessions WHERE id=$1 RETURNING id`, p.ID, actor, strings.TrimSpace(note)).Scan(&id)
	if err != nil {
		return 0, err
	}
	if p.Kind == "analysis" {
		var attached int64
		err := tx.QueryRowContext(ctx, `INSERT INTO ai_workflow_analyses(team_id,team_repository_id,status,source,started_at,automatically_queued,agent_session_id) VALUES($1,$2,'queued','agent',now(),$3,$4) ON CONFLICT(team_repository_id) WHERE status IN ('queued','running') DO NOTHING RETURNING id`, team, p.Team, auto, id).Scan(&attached)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, sessionRejection{409, "workflow analysis is already in flight"}
		}
		if err != nil {
			return 0, err
		}
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO agent_events(session_id,kind,payload) VALUES($1,'status',jsonb_build_object('status','queued','retry_of',$2::bigint))", id, p.ID)
	return id, err
}
func (d database) operatorRetry(ctx context.Context, id int64, actor string) (int64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	p, err := retrySource(ctx, tx, id, "")
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sessionRejection{404, "Session not found"}
	}
	if err != nil {
		return 0, err
	}
	if p.Status != "succeeded" && p.Status != "failed" && p.Status != "cancelled" {
		return 0, sessionRejection{409, fmt.Sprintf("Session is %s; retry it once it has finished", p.Status)}
	}
	if p.Memory != nil {
		worker, err := loadRunner(ctx, tx)
		if err != nil {
			return 0, err
		}
		if err := checkMemory(worker, *p.Memory); err != nil {
			return 0, err
		}
	}
	next, err := copyAttempt(ctx, tx, p, actor, "", false)
	if err != nil {
		return 0, err
	}
	return next, tx.Commit()
}
func (a *agentAPI) retrySession(w http.ResponseWriter, r *http.Request, id int64, actor string) {
	if actor == "" {
		actor = "operator"
	}
	next, err := a.store.operatorRetry(r.Context(), id, actor)
	var refused sessionRejection
	switch {
	case errors.As(err, &refused):
		reject(w, refused.code, refused.message)
	case err != nil:
		http.Error(w, "Internal Server Error", 500)
	default:
		a.watchers.notify(next)
		rows, err := a.store.summaries(r.Context(), &next, "", nil, 1)
		if err != nil || len(rows) != 1 {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 202, rows[0])
	}
}
func workerRetry(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	id, ok := intArg(call.arguments["session_id"])
	note, valid := call.arguments["note"].(string)
	if !ok || !valid || len(call.arguments) != 2 {
		return nil, 0, errArguments
	}
	p, err := retrySource(ctx, tx, id, worker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, errNotAssigned
	}
	if err != nil {
		return nil, 0, err
	}
	if p.Ref == "" {
		return json.RawMessage("null"), 0, nil
	}
	var successor *int64
	var attempts int
	err = tx.QueryRowContext(ctx, "SELECT min(id) FILTER(WHERE id>$2),count(*) FROM agent_sessions WHERE trigger_ref=$1", p.Ref, p.ID).Scan(&successor, &attempts)
	if err != nil {
		return nil, 0, err
	}
	if successor != nil {
		result, _ := json.Marshal(*successor)
		return result, 0, nil
	}
	if attempts >= 3 || p.Status != "failed" && p.Status != "succeeded" || p.Kind == "security-analysis" || p.Kind == "security-fix" || p.Kind == "security-fleet" {
		return json.RawMessage("null"), 0, nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT retry_attempt"); err != nil {
		return nil, 0, err
	}
	next, err := copyAttempt(ctx, tx, p, "the runner", note, true)
	var refused sessionRejection
	if errors.As(err, &refused) {
		_, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT retry_attempt")
		return json.RawMessage("null"), 0, err
	}
	if err != nil {
		return nil, 0, err
	}
	result, _ := json.Marshal(next)
	return result, next, nil
}

func scopeDigest(slug, branch string, paths []byte) (string, error) {
	var roots []string
	if err := json.Unmarshal(paths, &roots); err != nil {
		return "", err
	}
	slices.Sort(roots)
	list := make([]any, len(roots))
	for i, root := range roots {
		list[i] = root
	}
	var data strings.Builder
	if err := receiptJSON(&data, []any{slug, branch, list}); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data.String()))), nil
}

func analysisRefreshDays() int {
	days, err := strconv.Atoi(setting("LOGOS_AGENT_ANALYSIS_REFRESH_DAYS", "30"))
	if err != nil || days < 1 || days > 36500 {
		return 30
	}
	return days
}

// Lock the linked repository before validating the GitHub observation.
func validateAnalysisCycle(ctx context.Context, tx *sql.Tx, repo int64, ref []string) error {
	days := analysisRefreshDays()
	var cycle string
	var lastSHA *string
	var due bool
	err := tx.QueryRowContext(ctx, `SELECT id::text,commit_sha,coalesce(finished_at<=now()-make_interval(days=>$2),false) FROM ai_workflow_analyses WHERE team_repository_id=$1 AND status='succeeded' ORDER BY finished_at DESC NULLS LAST,id DESC LIMIT 1`, repo, days).Scan(&cycle, &lastSHA, &due)
	if errors.Is(err, sql.ErrNoRows) || err == nil && cycle != ref[4] {
		return sessionRejection{409, "the latest successful workflow analysis changed"}
	}
	if err != nil {
		return err
	}
	eligible := lastSHA != nil && *lastSHA != ref[2] && due
	if ref[3] == "release" {
		if err := tx.QueryRowContext(ctx, "SELECT NOT EXISTS(SELECT 1 FROM ai_workflow_analyses WHERE team_repository_id=$1 AND status='succeeded' AND commit_sha=$2)", repo, ref[2]).Scan(&eligible); err != nil {
			return err
		}
	}
	var attempts int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM ai_workflow_analyses a JOIN agent_sessions s ON s.id=a.agent_session_id WHERE a.team_repository_id=$1 AND a.automatically_queued AND s.trigger_ref LIKE 'workflow-analysis:%' AND split_part(s.trigger_ref,':',4)=$2 AND split_part(s.trigger_ref,':',3)=$3 AND ($4='release' OR (split_part(s.trigger_ref,':',5)='branch' AND split_part(s.trigger_ref,':',6)=$5))`, repo, ref[2], ref[1], ref[3], ref[4]).Scan(&attempts)
	if err != nil {
		return err
	}
	if !eligible || attempts >= 3 {
		return sessionRejection{409, "this workflow analysis target is already covered, not due, or out of attempts"}
	}
	return nil
}
