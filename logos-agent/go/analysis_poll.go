package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed prompts/workflow_analysis.txt
var workflowAnalysisTask string

const analysisCreator = "logos-agent (analysis)"

type analysisLink struct {
	ID, Team          int64
	Slug, URL, Branch string
	Paths             []string
	SuccessID         int64
	Commit            string
	Finished          *time.Time
	Covered, Attempts []string
}
type analysisTarget struct{ SHA, Scope, Kind, Cycle string }

func (l analysisLink) scope() (string, error) {
	paths, err := json.Marshal(l.Paths)
	if err != nil {
		return "", err
	}
	return scopeDigest(strings.ToLower(l.Slug), l.Branch, paths)
}

const availableAnalysisLink = `tr.automatic_workflow_analysis
 AND NOT EXISTS(SELECT 1 FROM ai_workflow_analyses a WHERE a.team_repository_id=tr.id AND a.status IN ('queued','running'))
 AND NOT EXISTS(SELECT 1 FROM agent_sessions s WHERE s.team_repository_id=tr.id AND s.trigger_kind='analysis' AND s.status IN ('queued','starting','running','paused','finalizing'))`
const analysisLinkColumns = `tr.id,tr.team_id,tr.repo_slug,tr.repo_url,coalesce(nullif(tr.branch,''),'main'),coalesce(to_jsonb(tr.paths),'[]')`

func (d database) analysisLinks(ctx context.Context, nightly bool) ([]analysisLink, error) {
	query := `SELECT ` + analysisLinkColumns + ` FROM team_repositories tr WHERE ` + availableAnalysisLink + `
 AND NOT EXISTS(SELECT 1 FROM ai_workflow_analyses a WHERE a.team_repository_id=tr.id AND a.status='succeeded') ORDER BY tr.id LIMIT 20`
	if nightly {
		query = `SELECT ` + analysisLinkColumns + `,latest.id,coalesce(latest.commit_sha,''),latest.finished_at,
		 (SELECT coalesce(json_agg(a.commit_sha),'[]') FROM ai_workflow_analyses a WHERE a.team_repository_id=tr.id AND a.status='succeeded' AND a.commit_sha IS NOT NULL),
		 (SELECT coalesce(json_agg(s.trigger_ref),'[]') FROM ai_workflow_analyses a JOIN agent_sessions s ON s.id=a.agent_session_id
		  WHERE a.team_repository_id=tr.id AND a.automatically_queued AND s.no_push AND s.trigger_kind='analysis' AND s.trigger_ref LIKE 'workflow-analysis:%')
		 FROM team_repositories tr JOIN LATERAL
		 (SELECT id,commit_sha,finished_at FROM ai_workflow_analyses a WHERE a.team_repository_id=tr.id AND a.status='succeeded' ORDER BY finished_at DESC NULLS LAST,id DESC LIMIT 1) latest ON true
		 WHERE ` + availableAnalysisLink + ` ORDER BY tr.id`
	}
	rows, err := d.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []analysisLink
	for rows.Next() {
		var l analysisLink
		var paths, covered, attempts []byte
		dest := []any{&l.ID, &l.Team, &l.Slug, &l.URL, &l.Branch, &paths}
		if nightly {
			dest = append(dest, &l.SuccessID, &l.Commit, &l.Finished, &covered, &attempts)
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(paths, &l.Paths); err != nil {
			return nil, err
		}
		if nightly {
			if err := json.Unmarshal(covered, &l.Covered); err != nil {
				return nil, err
			}
			if err := json.Unmarshal(attempts, &l.Attempts); err != nil {
				return nil, err
			}
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

func (d database) reconcileAnalyses(ctx context.Context) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, update := range []string{
		`UPDATE ai_workflow_analyses a SET status='failed',error=coalesce(a.error,'agent session ended without ingest'),finished_at=coalesce(a.finished_at,now())
		 FROM agent_sessions s WHERE s.id=a.agent_session_id AND a.status IN ('queued','running') AND s.status IN ('failed','cancelled','succeeded')
		 AND NOT EXISTS(SELECT 1 FROM ai_workflow_analyses ok WHERE ok.agent_session_id=s.id AND ok.status='succeeded')`,
		`UPDATE ai_workflow_analyses a SET status='failed',error=coalesce(error,'agent session missing'),finished_at=coalesce(finished_at,now())
		 WHERE status IN ('queued','running') AND agent_session_id IS NOT NULL AND NOT EXISTS(SELECT 1 FROM agent_sessions s WHERE s.id=a.agent_session_id)`,
		`UPDATE ai_workflow_analyses SET status='failed',error=coalesce(error,'queued without a session'),finished_at=coalesce(finished_at,now())
		 WHERE status='queued' AND agent_session_id IS NULL AND started_at<now()-interval '10 minutes'`,
	} {
		if _, err := tx.ExecContext(ctx, update); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (d database) automationSelection(ctx context.Context) (*selection, error) {
	s, err := d.inferenceSelection(ctx)
	if err != nil {
		return nil, err
	}
	switch s.Mode {
	case "local":
		policy := d.localModels(ctx)
		if policy.OK && (s.Model == nil || policy.names[strings.ToLower(*s.Model)] != "") {
			return &s, nil
		}
	case "cloud":
		if !remoteConfigured() {
			return nil, nil
		}
		options, err := d.cloudChoices(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range options {
			if s.matches(c) {
				return &s, nil
			}
		}
	}
	return nil, nil
}

func (d database) queueAnalysis(ctx context.Context, link analysisLink, target *analysisTarget, expected selection) (int64, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var slug, repoURL, branch string
	var team int64
	var paths []byte
	const lockAnalysisLink = `SELECT tr.team_id,tr.repo_slug,tr.repo_url,coalesce(nullif(tr.branch,''),'main'),coalesce(to_jsonb(tr.paths),'[]')
	 FROM team_repositories tr WHERE tr.id=$1 AND ` + availableAnalysisLink + ` FOR UPDATE`
	err = tx.QueryRowContext(ctx, lockAnalysisLink, link.ID).Scan(&team, &slug, &repoURL, &branch, &paths)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !strings.EqualFold(slug, link.Slug) || team != link.Team {
		return 0, nil
	}
	ref := fmt.Sprintf("team-repository:%d", link.ID)
	var base *string
	if target != nil {
		digest, err := scopeDigest(strings.ToLower(slug), branch, paths)
		if err != nil {
			return 0, err
		}
		ref = fmt.Sprintf("workflow-analysis:%d:%s:%s:%s:%s", link.ID, target.Scope, target.SHA, target.Kind, target.Cycle)
		match := analysisRef.FindStringSubmatch(ref)
		if match == nil || digest != target.Scope {
			return 0, nil
		}
		err = validateAnalysisCycle(ctx, tx, link.ID, match)
		var changed sessionRejection
		if errors.As(err, &changed) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		base = &branch
	} else {
		var covered bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM ai_workflow_analyses WHERE team_repository_id=$1 AND status='succeeded')", link.ID).Scan(&covered); err != nil {
			return 0, err
		}
		if covered {
			return 0, nil
		}
	}
	s, err := loadSelection(ctx, tx)
	if err != nil {
		return 0, err
	}
	if !reflect.DeepEqual(s, expected) {
		return 0, nil
	}
	if s.Mode == "cloud" {
		ok, err := compatiblePin(ctx, tx, s, &link.ID, true)
		if err != nil || !ok {
			return 0, err
		}
	} else {
		s.ProviderID, s.ModelID, s.base = nil, nil, nil
	}
	var workspace int64
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_workspaces(name,base_branch,volume_name,created_by,ephemeral)
	 VALUES($1,$2,$3,$4,true) ON CONFLICT(name) DO UPDATE SET base_branch=EXCLUDED.base_branch,archived_at=NULL,
	 ephemeral=CASE WHEN agent_workspaces.archived_at IS NULL THEN agent_workspaces.ephemeral ELSE true END RETURNING id`,
		fmt.Sprintf("analysis-team-%d-repo-%d", team, link.ID), branch, freshVolume(), analysisCreator).Scan(&workspace)
	if err != nil {
		return 0, err
	}
	if err := lockWorkspaceTarget(ctx, tx, workspace, slug, branch); err != nil {
		var busy sessionRejection
		if errors.As(err, &busy) {
			return 0, nil
		}
		return 0, err
	}
	var roots []string
	if err := json.Unmarshal(paths, &roots); err != nil {
		return 0, err
	}
	pathText := "(entire repository)"
	if len(roots) > 0 {
		pathText = strings.Join(roots, ", ")
	}
	task := strings.NewReplacer("{{", "{", "}}", "}", "{repo_slug}", slug, "{repo_url}", repoURL, "{paths}", pathText).Replace(workflowAnalysisTask)
	if target != nil {
		task += "\nAnalyse the prepared checkout at commit " + target.SHA + ". Do not switch revisions.\n"
	}
	var id, attached int64
	err = tx.QueryRowContext(ctx, `INSERT INTO agent_sessions(workspace_id,task,model,status,created_by,open_pull_request,deploy_to_dev,screenshot_paths,no_push,trigger_kind,trigger_ref,priority,priority_reason,repo_url,repo_slug,team_repository_id,repo_base_branch,inference_provider_id,inference_model_id,inference_base_url)
	 VALUES($1,$2,$3,'queued',$4,false,false,'[]',true,'analysis',$5,10,'workflow analysis — spare capacity',$6,$7,$8,$9,$10,$11,$12) RETURNING id`, workspace, task, s.Model, analysisCreator, ref, repoURL, slug, link.ID, base, s.ProviderID, s.ModelID, s.base).Scan(&id)
	if err != nil {
		return 0, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO ai_workflow_analyses(team_id,team_repository_id,status,source,started_at,automatically_queued,agent_session_id)
	 VALUES($1,$2,'queued','agent',now(),true,$3) ON CONFLICT(team_repository_id) WHERE status IN ('queued','running') DO NOTHING RETURNING id`, team, link.ID, id).Scan(&attached)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (d *releaseDiscovery) target(ctx context.Context, now time.Time, link analysisLink) (*analysisTarget, error) {
	scope, err := link.scope()
	if err != nil {
		return nil, err
	}
	head := d.head(ctx, link.Slug, link.Branch)
	releases := d.stable(ctx, link.Slug)
	if head == "" || link.SuccessID == 0 || link.Finished == nil {
		return nil, nil
	}
	cycle := strconv.FormatInt(link.SuccessID, 10)
	releaseAttempts := map[string]int{}
	branchAttempts := 0
	for _, ref := range link.Attempts {
		parts := analysisRef.FindStringSubmatch(ref)
		if parts == nil || parts[1] != scope {
			continue
		}
		releaseAttempts[parts[2]]++
		if parts[3] == "branch" && parts[4] == cycle && parts[2] == head {
			branchAttempts++
		}
	}
	previous := link.Commit
	if !gitCommitSHA.MatchString(previous) {
		previous = ""
	}
	for _, r := range releases {
		if !r.Published.After(*link.Finished) {
			continue
		}
		sha := d.tagCommit(ctx, link.Slug, r.Tag)
		if sha == "" || sha == previous || slices.Contains(link.Covered, sha) || releaseAttempts[sha] >= 3 {
			continue
		}
		if d.compare(ctx, link.Slug, sha, head) != "yes" || previous != "" && d.compare(ctx, link.Slug, sha, previous) != "no" {
			continue
		}
		return &analysisTarget{sha, scope, "release", cycle}, nil
	}
	if previous != "" && head != previous && branchAttempts < 3 && !link.Finished.AddDate(0, 0, analysisRefreshDays()).After(now) {
		return &analysisTarget{head, scope, "branch", cycle}, nil
	}
	return nil, nil
}

type analysisSchedule struct{ nightlyDate string }

func (s *analysisSchedule) poll(ctx context.Context, d database, g *gitHubClient, now time.Time) (int, error) {
	if err := d.reconcileAnalyses(ctx); err != nil {
		return 0, err
	}
	selected, err := d.automationSelection(ctx)
	if err != nil || selected == nil {
		return 0, err
	}
	links, err := d.analysisLinks(ctx, false)
	if err != nil {
		return 0, err
	}
	queued := 0
	for _, link := range links {
		id, err := d.queueAnalysis(ctx, link, nil, *selected)
		if err != nil {
			return queued, err
		}
		if id != 0 {
			queued++
		}
	}
	hour, err := strconv.Atoi(setting("LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC", "0"))
	if err != nil {
		hour = 0
	}
	today := now.UTC().Format(time.DateOnly)
	if today == s.nightlyDate || now.UTC().Hour() != hour {
		return queued, nil
	}
	links, err = d.analysisLinks(ctx, true)
	if err != nil {
		return queued, err
	}
	discovery := newReleaseDiscovery(g)
	for _, link := range links {
		target, err := discovery.target(ctx, now, link)
		if err != nil {
			return queued, err
		}
		if target != nil {
			id, err := d.queueAnalysis(ctx, link, target, *selected)
			if err != nil {
				return queued, err
			}
			if id != 0 {
				queued++
			}
		}
	}
	s.nightlyDate = today
	return queued, nil
}
