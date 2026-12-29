package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const latestOtherAnalysis = `SELECT id FROM ai_workflow_analyses WHERE team_repository_id=$1 AND id<>$2 AND status='succeeded' ORDER BY finished_at DESC NULLS LAST,id DESC LIMIT 1`

func analysisRows(ctx context.Context, tx *sql.Tx, statement string, args ...any) ([]analysisRow, error) {
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []analysisRow
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var row analysisRow
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&row); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
func previousAnalysis(ctx context.Context, tx *sql.Tx, repoID, id int64) ([]analysisRow, []analysisRow, error) {
	workflows, err := analysisRows(ctx, tx, `SELECT to_jsonb(w) FROM ai_workflows w WHERE w.analysis_id=(`+latestOtherAnalysis+`) ORDER BY sort_order,id`, repoID, id)
	if err != nil {
		return nil, nil, err
	}
	recs, err := analysisRows(ctx, tx, `WITH RECURSIVE previous AS MATERIALIZED(SELECT r.id,r.file_path,r.start_line,w.name AS workflow_name,r.review_status,r.detected_model,r.model_set_by_owner,r.previous_recommendation_id FROM ai_llm_call_recommendations r LEFT JOIN ai_workflows w ON w.id=r.workflow_id WHERE r.analysis_id=(`+latestOtherAnalysis+`)),
 chain AS(SELECT id AS start_id,id,review_status,previous_recommendation_id,0 AS depth FROM previous UNION ALL
 SELECT c.start_id,r.id,r.review_status,r.previous_recommendation_id,c.depth+1 FROM chain c JOIN ai_llm_call_recommendations r ON r.id=c.previous_recommendation_id WHERE c.review_status='pending' AND c.depth<50),
 decision AS(SELECT DISTINCT ON(c.start_id) c.start_id, to_jsonb(d) AS row FROM chain c JOIN ai_llm_call_recommendations d ON d.id=c.id WHERE c.review_status<>'pending' ORDER BY c.start_id,c.depth)
 SELECT to_jsonb(p)||jsonb_build_object('decision',d.row) FROM previous p LEFT JOIN decision d ON d.start_id=p.id ORDER BY p.id`, repoID, id)
	return workflows, recs, err
}
func saveWorkflows(ctx context.Context, tx *sql.Tx, sc *stepContext, id int64, fresh, recs []analysisRow, matches map[int]analysisRow) (map[string]int64, []analysisRow, error) {
	ids := map[string]int64{}
	for i, row := range fresh {
		if row == nil {
			continue
		}
		name := workflowName(row, i)
		diagram, owner, proposed, dismissed := diagramFor(rowText(row, "diagram_mermaid"), matches[i])
		order := int64(i)
		if v := row["sort_order"]; v != nil {
			parsed := rowInt(v)
			if parsed == nil {
				return nil, nil, errors.New("invalid workflow sort order")
			}
			order = *parsed
		}
		var workflow int64
		err := tx.QueryRowContext(ctx, `INSERT INTO ai_workflows(analysis_id,name,trigger_summary,diagram_mermaid,sort_order,diagram_set_by_owner,proposed_diagram_mermaid,dismissed_diagram_mermaid) VALUES($1,$2,$3,$4,$5,$6,$7,$8) RETURNING id`, id, name, textValue(rowText(row, "trigger_summary")), diagram, order, owner, proposed, dismissed).Scan(&workflow)
		if err != nil {
			return nil, nil, err
		}
		ids[name] = workflow
		sc.keys[workflow] = workflowKey(name)
		if previous := rowInt(matches[i]["id"]); previous != nil {
			sc.previousWorkflow[workflow] = *previous
		}
		for _, nested := range asRows(row["recommendations"]) {
			if nested != nil {
				copyRow := make(analysisRow, len(nested)+1)
				for k, v := range nested {
					copyRow[k] = v
				}
				copyRow["workflow"] = name
				recs = append(recs, copyRow)
			}
		}
	}
	return ids, recs, nil
}
func parsedRecommendations(recs []analysisRow) []analysisRow {
	out := make([]analysisRow, 0, len(recs))
	for _, r := range recs {
		if r == nil {
			continue
		}
		path := strings.TrimSpace(rowText(r, "file_path"))
		if path == "" {
			continue
		}
		copyRow := make(analysisRow, len(r)+2)
		for k, v := range r {
			copyRow[k] = v
		}
		copyRow["file_path"] = path
		workflow := rowText(r, "workflow")
		if workflow == "" {
			workflow = rowText(r, "workflow_name")
		}
		copyRow["workflow_name"] = strings.TrimSpace(workflow)
		out = append(out, copyRow)
	}
	return out
}
func saveRecommendations(ctx context.Context, tx *sql.Tx, sc *stepContext, id, team int64, recs, prev []analysisRow, ids map[string]int64) error {
	sites := parsedRecommendations(recs)
	matches := matchSites(prev, sites)
	slos := make([]string, len(sites))
	orders := make([][]string, len(sites))
	reviews := make([]reviewDecision, len(sites))
	workflows := make([]*int64, len(sites))
	for i, r := range sites {
		slo := rowText(r, "recommended_slo")
		if slo == "" {
			slo = rowText(r, "recommended_sla")
		}
		slo = strings.TrimSpace(slo)
		if slo != "ux-critical" && slo != "ux-background" {
			slo = "ux-high-prio"
		}
		slos[i] = slo
		orders[i] = priorityList(r["objective_priority"], slo)
		prior, _ := matches[i]["decision"].(map[string]any)
		reviews[i] = carriedReview(prior, slo, orders[i])
		if wf, ok := ids[rowText(r, "workflow_name")]; ok {
			workflows[i] = &wf
		}
	}
	// Decisions are worked out before any row is written: a new step starts confirmed when its call site was
	// already decided.
	stepIDs, err := insertSteps(ctx, tx, sc, sites, workflows, slos, reviews)
	if err != nil {
		return err
	}
	for i, r := range sites {
		slo, review := slos[i], reviews[i]
		encoded, _ := json.Marshal(orders[i])
		old := matches[i]
		owner := old["model_set_by_owner"] == true
		model := textValue(rowText(r, "detected_model"))
		if owner {
			model = textValue(rowText(old, "detected_model"))
		}
		var step *int64
		if v, ok := stepIDs[i]; ok {
			step = &v
		}
		flags, ok := r["traffic_flags"].(map[string]any)
		if !ok {
			flags = map[string]any{}
		}
		traffic, _ := json.Marshal(flags)
		_, err := tx.ExecContext(ctx, `INSERT INTO ai_llm_call_recommendations(analysis_id,workflow_id,step_id,team_id,file_path,start_line,end_line,code_url,detected_model,model_set_by_owner,recommended_slo,objective_priority,confidence,justification,traffic_flags,review_status,review_carried_over,confirmed_slo,confirmed_objective_priority,api_key_id,reviewed_by,reviewed_at,previous_recommendation_id)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::jsonb,$13,$14,$15::jsonb,$16,$17,$18,$19::jsonb,$20,$21,$22,$23)`, id, workflows[i], step, team, rowText(r, "file_path"), rowInt(r["start_line"]), rowInt(r["end_line"]), textValue(rowText(r, "code_url")), model, owner, slo, string(encoded), parseConfidence(r["confidence"]), rowText(r, "justification"), string(traffic), review.status, review.status != "pending", review.slo, review.priority, review.key, review.by, review.when, old["id"])
		if err != nil {
			return err
		}
	}
	return nil
}
func importAnalysis(ctx context.Context, tx *sql.Tx, p retryParent, doc analysisRow, scope string) error {
	var team int64
	var slug, branch string
	var paths []byte
	err := tx.QueryRowContext(ctx, `SELECT team_id,lower(repo_slug),coalesce(nullif(branch,''),'main'),coalesce(to_jsonb(paths),'[]') FROM team_repositories WHERE id=$1 FOR UPDATE`, p.Team).Scan(&team, &slug, &branch, &paths)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("team_repository %d does not exist", *p.Team)
	}
	if err != nil {
		return err
	}
	if scope != "" {
		current, err := scopeDigest(slug, branch, paths)
		if err != nil {
			return err
		}
		if scope != current {
			return errors.New("the linked branch or analysis paths changed")
		}
	}
	expected := strings.ToLower(strings.TrimSpace(p.Slug))
	if expected != "" && slug != "" && expected != slug {
		return fmt.Errorf("session targeted %s but link now points at %s", expected, slug)
	}
	sha := textValue(rowText(doc, "commit_sha"))
	var id int64
	var imported bool
	sc := newStepContext(team)
	err = tx.QueryRowContext(ctx, "SELECT id, status='succeeded' FROM ai_workflow_analyses WHERE agent_session_id=$1 ORDER BY id DESC LIMIT 1 FOR UPDATE", p.ID).Scan(&id, &imported)
	// A restarted finalizer submits the same session with a new request ID.
	// Its first import already committed, and owners may have reviewed it.
	if err == nil && imported {
		return nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRowContext(ctx, "INSERT INTO ai_workflow_analyses(team_id,team_repository_id,commit_sha,status,source,agent_session_id,started_at,finished_at) VALUES($1,$2,$3,'succeeded','agent',$4,now(),now()) RETURNING id", team, p.Team, sha, p.ID).Scan(&id)
	} else if err == nil {
		_, err = tx.ExecContext(ctx, "UPDATE ai_workflow_analyses SET commit_sha=$1,status='succeeded',source='agent',error=NULL,finished_at=now() WHERE id=$2", sha, id)
		// A re-ingest replaces the steps; their tags and confirmed SLOs carry onto the new ones.
		if err == nil {
			sc.own, sc.reserved, err = ownSteps(ctx, tx, id)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, "DELETE FROM ai_llm_call_recommendations WHERE analysis_id=$1", id)
		}
		if err == nil {
			_, err = tx.ExecContext(ctx, "DELETE FROM ai_workflows WHERE analysis_id=$1", id)
		}
	}
	if err != nil {
		return err
	}
	// Tags are unique per team, across repositories: allocate them only under the team lock. The replaced steps'
	// tags stay reserved for their own successors.
	if sc.taken, err = lockTeamTags(ctx, tx, team); err != nil {
		return err
	}
	for tag := range sc.reserved {
		sc.taken[tag] = true
	}
	prev, priorRecs, err := previousAnalysis(ctx, tx, *p.Team, id)
	if err != nil {
		return err
	}
	fresh, recs := asRows(doc["workflows"]), asRows(doc["recommendations"])
	matches := matchWorkflows(prev, priorRecs, fresh, recs)
	var matched []int64
	for _, row := range matches {
		if workflow := rowInt(row["id"]); workflow != nil {
			matched = append(matched, *workflow)
		}
	}
	if sc.previous, err = previousSteps(ctx, tx, matched); err != nil {
		return err
	}
	ids, recs, err := saveWorkflows(ctx, tx, sc, id, fresh, recs, matches)
	if err != nil {
		return err
	}
	return saveRecommendations(ctx, tx, sc, id, team, recs, priorRecs, ids)
}

func analysisCancelled(ctx context.Context, tx *sql.Tx, id int64, worker string) (bool, error) {
	var cancelled bool
	err := tx.QueryRowContext(ctx, `SELECT status='cancelled' OR starts_with(coalesce(error,''),'cancel_requested:')
		FROM agent_sessions WHERE id=$1 AND worker_id=$2 FOR UPDATE`, id, worker).Scan(&cancelled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, errNotAssigned
	}
	return cancelled, err
}

func failAnalysis(ctx context.Context, tx *sql.Tx, id int64, message string) error {
	if message == "" {
		message = "analysis failed"
	}
	_, err := tx.ExecContext(ctx, "UPDATE ai_workflow_analyses SET status='failed',finished_at=now(),error=left($1,2000) WHERE agent_session_id=$2 AND status IN ('queued','running')", message, id)
	return err
}
func submitAnalysis(ctx context.Context, tx *sql.Tx, worker string, call workerWrite) (json.RawMessage, int64, error) {
	args := call.arguments
	id, ok := intArg(args["session_id"])
	doc, valid := args["payload"].(map[string]any)
	sha, hasSHA := args["trusted_sha"]
	trusted, isText := sha.(string)
	if !ok || !valid || !hasSHA || sha != nil && !isText || len(args) != 3 {
		return nil, 0, errArguments
	}
	p, err := retrySource(ctx, tx, id, worker)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, errNotAssigned
	}
	if err != nil {
		return nil, 0, err
	}
	if p.Kind != "analysis" || !p.Private {
		return nil, 0, errArguments
	}
	empty := json.RawMessage("null")
	if cancelled, err := analysisCancelled(ctx, tx, id, worker); err != nil || cancelled {
		return empty, 0, err
	}
	if p.Team == nil {
		return empty, 0, failAnalysis(ctx, tx, id, "session has no team_repository_id")
	}
	scope := ""
	if ref := analysisRef.FindStringSubmatch(p.Ref); ref != nil {
		scope = ref[1]
		if trusted != ref[2] || doc["commit_sha"] != ref[2] || doc["unchanged"] == true {
			return empty, 0, failAnalysis(ctx, tx, id, "analysis result did not prove the pinned checkout")
		}
	}
	if doc["unchanged"] == true {
		var previous *string
		err := tx.QueryRowContext(ctx, "SELECT commit_sha FROM ai_workflow_analyses WHERE team_repository_id=$1 AND status='succeeded' ORDER BY finished_at DESC NULLS LAST,id DESC LIMIT 1", p.Team).Scan(&previous)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
		reported := strings.TrimSpace(rowText(doc, "commit_sha"))
		if previous == nil || reported == "" || *previous != reported {
			return empty, 0, failAnalysis(ctx, tx, id, "reported unchanged, but not at the analysed commit")
		}
		_, err = tx.ExecContext(ctx, "UPDATE ai_workflow_analyses SET status='skipped',commit_sha=$1,error=NULL,finished_at=now() WHERE agent_session_id=$2 AND status IN ('queued','running')", reported, id)
		return empty, 0, err
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT import_analysis"); err != nil {
		return nil, 0, err
	}
	if err = importAnalysis(ctx, tx, p, doc, scope); err != nil {
		if _, e := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT import_analysis"); e != nil {
			return nil, 0, e
		}
		return empty, 0, failAnalysis(ctx, tx, id, err.Error())
	}
	return empty, 0, nil
}
