package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"unicode/utf8"
)

//go:embed prompts/repository_environment.txt
var repositoryEnvironment string

type manualSession struct {
	Workspace              int64
	Task                   string
	Model                  *string
	OpenPR, NoPush, Deploy bool
	Paths                  []string
	Repository, Memory     *int64
}
type sessionRejection struct {
	code    int
	message string
}

func (e sessionRejection) Error() string { return e.message }
func decodeManual(r io.Reader) (manualSession, bool) {
	input := manualSession{OpenPR: true, Paths: []string{}}
	var data map[string]any
	d := json.NewDecoder(r)
	d.UseNumber()
	if d.Decode(&data) != nil || data == nil || d.Decode(new(any)) != io.EOF {
		return input, false
	}
	var ok bool
	input.Workspace, ok = intArg(data["workspace_id"])
	if !ok {
		return input, false
	}
	task, ok := data["task"].(string)
	n := utf8.RuneCountInString(task)
	if !ok || n < 8 || n > 8000 {
		return input, false
	}
	input.Task = task
	if v := data["model"]; v != nil {
		model, ok := v.(string)
		if !ok || utf8.RuneCountInString(model) > 200 {
			return input, false
		}
		input.Model = &model
	}
	for _, f := range []struct {
		name string
		flag *bool
	}{{"open_pull_request", &input.OpenPR}, {"no_push", &input.NoPush}, {"deploy_to_dev", &input.Deploy}} {
		if v, found := data[f.name]; found {
			b, ok := boolArg(v)
			if !ok {
				return input, false
			}
			*f.flag = b
		}
	}
	if v, provided := data["screenshot_paths"]; provided {
		paths, ok := v.([]any)
		if !ok || len(paths) > 10 {
			return input, false
		}
		for _, raw := range paths {
			p, ok := raw.(string)
			if !ok || !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
				return input, false
			}
			input.Paths = append(input.Paths, p)
		}
	}
	if v := data["team_repository_id"]; v != nil {
		id, ok := intArg(v)
		if !ok || id < 1 {
			return input, false
		}
		input.Repository = &id
	}
	if v := data["memory_override_mb"]; v != nil {
		raw, ok := v.(json.Number)
		if !ok {
			return input, false
		}
		n, err := raw.Int64()
		if err != nil || n < 512 || n > 1048576 {
			return input, false
		}
		input.Memory = &n
	}
	return input, true
}
func (p localPolicy) refuse(model *string) error {
	if !p.OK {
		return sessionRejection{400, "no model may be used: " + p.Detail}
	}
	name := p.Default
	if model != nil && strings.TrimSpace(*model) != "" {
		name = strings.TrimSpace(*model)
	}
	if name != "" && p.names[strings.ToLower(name)] != "" {
		return nil
	}
	summary := strings.Join(p.Offered[:min(8, len(p.Offered))], ", ")
	if len(p.Offered) > 8 {
		summary += fmt.Sprintf(", … (%d in total)", len(p.Offered))
	}
	if name == "" {
		if configured := strings.TrimSpace(os.Getenv("LOGOS_AGENT_DEFAULT_MODEL")); configured != "" {
			return sessionRejection{400, fmt.Sprintf("the configured default model '%s' is not served locally by this runner's key (%s)", configured, summary)}
		}
		return sessionRejection{400, fmt.Sprintf("no model was named, and this key reaches several local models, so there is no single default to fall back on (%s). Name one, or set LOGOS_AGENT_DEFAULT_MODEL.", summary)}
	}
	return sessionRejection{400, fmt.Sprintf("'%s' is not among the locally served models this runner's key may use (%s)", name, summary)}
}

type manualRepository struct{ URL, Slug, Branch, Verify, Instructions *string }

func nonempty(s *string, fallback string) string {
	if s != nil && *s != "" {
		return *s
	}
	return fallback
}
func (repo manualRepository) task(input string) string {
	return fmt.Sprintf("%s\n\n%s\n\nRepository: %s\nBase branch: %s\nBuild and test command: %s\n\nRepository instructions:\n%s", strings.TrimSpace(input), strings.TrimSpace(repositoryEnvironment), nonempty(repo.Slug, ""), nonempty(repo.Branch, "main"), nonempty(repo.Verify, "(not configured)"), nonempty(repo.Instructions, "(follow the repository documentation)"))
}
func compatiblePin(ctx context.Context, tx *sql.Tx, s selection, repo *int64, workflowAnalysis bool) (bool, error) {
	if !remoteConfigured() || s.base == nil || !validProviderURL(*s.base) {
		return false, nil
	}
	var allowed bool
	const authorizedCloudPin = `SELECT EXISTS(SELECT 1 FROM (` + cloudCatalogSQL + `) options(pid,provider,mid,model,url)
 WHERE options.pid=$1 AND options.mid=$2 AND options.model=$3 AND options.url=$4 AND
 ($5::bigint IS NULL OR EXISTS (SELECT 1 FROM team_repositories tr JOIN team_privacy_providers allowed ON tr.team_id=allowed.team_id
 WHERE tr.id=$5 AND (CASE WHEN $6 THEN tr.automatic_workflow_analysis ELSE tr.agent_enabled END) AND allowed.provider_id=options.pid)))`
	err := tx.QueryRowContext(ctx, authorizedCloudPin, s.ProviderID, s.ModelID, s.Model, s.base, repo, workflowAnalysis).Scan(&allowed)
	return allowed, err
}
func (d database) queueManual(ctx context.Context, in manualSession, actor string) (int64, error) {
	if in.Deploy {
		return 0, sessionRejection{400, "Agent sessions no longer deploy to Dev automatically. Use the separate Dev deployment workflow."}
	}
	if in.Memory != nil {
		worker, err := d.runner(ctx)
		if err != nil {
			return 0, err
		}
		if err := checkMemory(worker, *in.Memory); err != nil {
			return 0, err
		}
	}
	var present bool
	if err := d.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_workspaces WHERE id=$1)", in.Workspace).Scan(&present); err != nil {
		return 0, err
	}
	if !present {
		return 0, sessionRejection{404, "Workspace not found"}
	}
	if in.NoPush && (in.OpenPR || len(in.Paths) > 0) {
		return 0, sessionRejection{400, "Private sessions cannot open a pull request or capture Dev screenshots"}
	}
	expected, err := d.inferenceSelection(ctx)
	if err != nil {
		return 0, err
	}
	if expected.Mode != "cloud" {
		choice := in.Model
		if expected.Model != nil && *expected.Model != "" {
			choice = expected.Model
		}
		if err := d.localModels(ctx).refuse(choice); err != nil {
			return 0, err
		}
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var repo manualRepository
	if in.Repository != nil {
		err := tx.QueryRowContext(ctx, "SELECT repo_url,repo_slug,coalesce(nullif(branch,''),'main'),verification_command,agent_instructions FROM team_repositories WHERE id=$1 AND agent_enabled FOR SHARE", *in.Repository).Scan(&repo.URL, &repo.Slug, &repo.Branch, &repo.Verify, &repo.Instructions)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, sessionRejection{404, "No linked repository with the coding agent enabled has this id"}
		}
		if err != nil {
			return 0, err
		}
		if len(in.Paths) > 0 {
			return 0, sessionRejection{400, "Dev screenshots are only available for the platform repository"}
		}
		in.Task = repo.task(in.Task)
	}
	if err := lockWorkspaceTarget(ctx, tx, in.Workspace, nonempty(repo.Slug, ""), nonempty(repo.Branch, "main")); err != nil {
		return 0, err
	}
	current, err := loadSelection(ctx, tx)
	if err != nil {
		return 0, err
	}
	if !reflect.DeepEqual(expected, current) {
		return 0, sessionRejection{409, "The Agent inference selection changed; retry with the new settings"}
	}
	if current.Mode == "cloud" {
		ok, err := compatiblePin(ctx, tx, current, in.Repository, false)
		if err != nil {
			return 0, err
		}
		if !ok {
			return 0, sessionRejection{409, "The selected remote Agent model is not eligible for this repository"}
		}
	}
	if current.Mode != "cloud" {
		current.ProviderID, current.ModelID, current.base = nil, nil, nil
	}
	if current.Model != nil {
		in.Model = current.Model
	}
	paths, _ := json.Marshal(in.Paths)
	var id int64
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_sessions(workspace_id,task,model,status,created_by,open_pull_request,deploy_to_dev,screenshot_paths,no_push,priority,
 repo_url,repo_slug,team_repository_id,verification_command,repo_base_branch,memory_override_mb,inference_provider_id,inference_model_id,inference_base_url)
 VALUES($1,$2,$3,'queued',$4,$5,false,$6::jsonb,$7,50,$8,$9,$10,$11,$12,$13,$14,$15,$16) RETURNING id`, in.Workspace, in.Task, in.Model, actor, in.OpenPR, string(paths), in.NoPush, repo.URL, repo.Slug, in.Repository, repo.Verify, repo.Branch, in.Memory, current.ProviderID, current.ModelID, current.base).Scan(&id)
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}
func (a *agentAPI) createSession(w http.ResponseWriter, r *http.Request) {
	user, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	input, ok := decodeManual(r.Body)
	if !ok {
		reject(w, 422, "Invalid manual session")
		return
	}
	id, err := a.store.queueManual(r.Context(), input, user.name)
	var failure sessionRejection
	if errors.As(err, &failure) {
		reject(w, failure.code, failure.message)
		return
	}
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	rows, err := a.store.summaries(r.Context(), &id, "", nil, 1)
	if err != nil || len(rows) != 1 {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	respond(w, 202, rows[0])
}

func lockWorkspaceTarget(ctx context.Context, tx *sql.Tx, workspace int64, repo, base string) error {
	var locked int64
	err := tx.QueryRowContext(ctx, "SELECT id FROM agent_workspaces WHERE id=$1 FOR UPDATE", workspace).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return sessionRejection{409, fmt.Sprintf("workspace %d does not exist", workspace)}
	}
	if err != nil {
		return err
	}
	var oldRepo string
	var busy bool
	err = tx.QueryRowContext(ctx, `SELECT coalesce((SELECT repo_slug FROM agent_sessions WHERE workspace_id=$1 ORDER BY id DESC LIMIT 1),''),
 EXISTS(SELECT 1 FROM agent_sessions WHERE workspace_id=$1 AND status IN ('queued','starting','running','paused','finalizing'))`, workspace).Scan(&oldRepo, &busy)
	if err != nil {
		return err
	}
	if !strings.EqualFold(oldRepo, repo) {
		if busy {
			return sessionRejection{409, "This workspace has work in flight for another repository; choose or create another workspace"}
		}
		if _, err := tx.ExecContext(ctx, "UPDATE agent_workspaces SET base_branch=$2 WHERE id=$1", workspace, base); err != nil {
			return err
		}
	}
	return nil
}

func checkMemory(worker *runnerStatus, memory int64) error {
	if worker != nil && worker.Healthy {
		ceiling := *worker.Limits.Budget
		if worker.Limits.Host != nil {
			ceiling = min(ceiling, *worker.Limits.Host)
		}
		if memory > int64(ceiling) {
			return sessionRejection{422, fmt.Sprintf("Custom RAM limit must not exceed %d MiB on this runner.", ceiling)}
		}
	}
	return nil
}
