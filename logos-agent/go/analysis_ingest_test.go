package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCarryOnlyUnambiguousOwnerDecisions(t *testing.T) {
	prev := []analysisRow{{"name": "Chat Flow"}, {"name": "Original"}, {"name": "Other"}}
	refs := []analysisRow{{"workflow_name": "Original", "file_path": "a.go"}, {"workflow_name": "Other", "file_path": "b.go"}}
	fresh := []analysisRow{{"name": "chat-flow"}, {"name": "new"}, {"name": "same overlap"}}
	recs := []analysisRow{{"workflow": "new", "file_path": "a.go"}, {"workflow": "same overlap", "file_path": "a.go"}}
	matched := matchWorkflows(prev, refs, fresh, recs)
	if len(matched) != 1 || matched[0]["name"] != "Chat Flow" {
		t.Fatal(matched)
	}
	recs[1]["file_path"] = "b.go"
	matched = matchWorkflows(prev, refs, fresh, recs)
	if len(matched) != 3 || matched[2]["name"] != "Other" {
		t.Fatal(matched)
	}
	owner := analysisRow{"diagram_set_by_owner": true, "diagram_mermaid": "flow", "dismissed_diagram_mermaid": "old"}
	kept, ok, proposed, _ := diagramFor("old  \n", owner)
	if !ok || kept != "flow" || proposed != nil {
		t.Fatal(kept, proposed)
	}
	_, _, proposed, _ = diagramFor("changed", owner)
	if proposed == nil || *proposed != "changed" {
		t.Fatal(proposed)
	}
	if order := priorityList([]any{"Price", "price", "bogus"}, "ux-critical"); !slices.Equal(order, []string{"price", "latency", "quality"}) {
		t.Fatal(order)
	}
	prev = []analysisRow{{"id": 1, "file_path": "x", "workflow_name": "a", "start_line": json.Number("5")}, {"id": 2, "file_path": "x", "workflow_name": "a", "start_line": json.Number("20")}, {"id": 3, "file_path": "y", "workflow_name": "b"}}
	fresh = []analysisRow{{"file_path": "x", "workflow_name": "a", "start_line": json.Number("21")}, {"file_path": "x", "workflow_name": "a", "start_line": json.Number("7")}, {"file_path": "y", "workflow_name": "renamed"}}
	sites := matchSites(prev, fresh)
	if sites[0]["id"] != 2 || sites[1]["id"] != 1 || sites[2]["id"] != 3 {
		t.Fatal(sites)
	}
	d := analysisRow{"review_status": "overridden", "recommended_slo": "ux-critical", "confirmed_slo": "ux-high-prio", "confirmed_objective_priority": []any{"price", "quality", "latency"}, "api_key_id": 4}
	if review := carriedReview(d, "ux-critical", objKeys); review.status != "pending" {
		t.Fatal(review)
	}
	if review := carriedReview(d, "ux-high-prio", []string{"price", "quality", "latency"}); review.status != "overridden" || review.key != 4 {
		t.Fatal(review)
	}
	d["review_status"] = "rejected"
	if review := carriedReview(d, "ux-critical", objKeys); review.status != "rejected" {
		t.Fatal(review)
	}
}
func testAnalysisIngestSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	_, err := d.Exec(`CREATE TEMP TABLE ai_workflows(id bigserial PRIMARY KEY,analysis_id bigint,name text,trigger_summary text,diagram_mermaid text,sort_order int,diagram_set_by_owner boolean,proposed_diagram_mermaid text,dismissed_diagram_mermaid text);
 CREATE TEMP TABLE ai_llm_call_recommendations(id bigserial PRIMARY KEY,analysis_id bigint,workflow_id bigint,team_id bigint,file_path text,start_line int,end_line int,code_url text,detected_model text,model_set_by_owner boolean,recommended_slo text,objective_priority jsonb,confidence double precision,justification text,traffic_flags jsonb,review_status text,review_carried_over boolean,confirmed_slo text,confirmed_objective_priority jsonb,api_key_id bigint,reviewed_by bigint,reviewed_at timestamptz,previous_recommendation_id bigint);
 UPDATE agent_sessions SET status='running',no_push=true,trigger_kind='analysis',trigger_ref='analysis-case',worker_id='worker' WHERE id=163;
 INSERT INTO ai_workflow_analyses(id,team_id,team_repository_id,status,source,commit_sha,agent_session_id,finished_at) VALUES(999,1,1,'succeeded','agent','prior',999,now()-interval '1 hour');
 INSERT INTO ai_workflows(id,analysis_id,name,diagram_mermaid,sort_order,diagram_set_by_owner) VALUES(999,999,'workflow','owner diagram',0,true);
 INSERT INTO ai_llm_call_recommendations(id,analysis_id,workflow_id,team_id,file_path,start_line,detected_model,model_set_by_owner,recommended_slo,objective_priority,review_status,api_key_id)
 VALUES(999,999,999,1,'lib.go',8,'owner model',true,'ux-high-prio','["quality","latency","price"]','accepted',7)`)
	if err != nil {
		t.Fatal(err)
	}
	seq := 0
	submit := func(owner, payload, sha string) error {
		t.Helper()
		seq++
		call, err := decodeWrite(strings.NewReader(fmt.Sprintf(`{"_request_id":"00000000-aafe-4333-8000-%012x","_issued_at":%d,"session_id":163,"payload":%s,"trusted_sha":%s}`, seq, time.Now().Unix(), payload, sha)), "submit_analysis")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = d.write(ctx, owner, call)
		return err
	}
	doc := `{"commit_sha":"current","workflows":[{"name":"Workflow","diagram_mermaid":"new diagram","recommendations":[{"file_path":"lib.go","start_line":9,"detected_model":"ignored","workflow_id":999}]}]}`
	if err := submit("other", doc, "null"); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET error='cancel_requested: fixture' WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", doc, "null"); err != nil {
		t.Fatal(err)
	}
	var published bool
	if err := d.QueryRow("SELECT EXISTS(SELECT 1 FROM ai_workflow_analyses WHERE agent_session_id=163 AND status='succeeded')").Scan(&published); err != nil || published {
		t.Fatal("imported a cancelled analysis", err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET error=NULL WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", doc, "null"); err != nil {
		t.Fatal(err)
	}
	var status, diagram, proposed, model, review string
	var key, prior int64
	if err := d.QueryRow(`SELECT a.status,w.diagram_mermaid,w.proposed_diagram_mermaid,r.detected_model,r.review_status,r.api_key_id,r.previous_recommendation_id
 FROM ai_workflow_analyses a JOIN ai_workflows w ON w.analysis_id=a.id JOIN ai_llm_call_recommendations r ON r.workflow_id=w.id WHERE a.agent_session_id=163 AND a.id<>999`).Scan(&status, &diagram, &proposed, &model, &review, &key, &prior); err != nil || status != "succeeded" || diagram != "owner diagram" || proposed != "new diagram" || model != "owner model" || review != "accepted" || key != 7 || prior != 999 {
		t.Fatal(status, diagram, proposed, model, review, key, prior, err)
	}
	// Simulate a restart after ingest committed but before the terminal transition.
	var workflowID, recommendationID int64
	if _, err := d.Exec("UPDATE agent_sessions SET status='finalizing' WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`UPDATE ai_workflows SET diagram_mermaid='reviewed diagram'
 WHERE analysis_id IN (SELECT id FROM ai_workflow_analyses WHERE agent_session_id=163) RETURNING id`).Scan(&workflowID); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("UPDATE ai_llm_call_recommendations SET review_status='rejected' WHERE workflow_id=$1 RETURNING id", workflowID).Scan(&recommendationID); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", doc, "null"); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow(`SELECT w.diagram_mermaid,r.review_status FROM ai_workflows w
 JOIN ai_llm_call_recommendations r ON r.workflow_id=w.id WHERE w.id=$1 AND r.id=$2`, workflowID, recommendationID).Scan(&diagram, &review); err != nil || diagram != "reviewed diagram" || review != "rejected" {
		t.Fatal("restart replaced a reviewed analysis", diagram, review, err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET status='running' WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE ai_workflow_analyses SET status='running' WHERE agent_session_id=163"); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", `{"unchanged":true,"commit_sha":"prior"}`, "null"); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT status FROM ai_workflow_analyses WHERE agent_session_id=163").Scan(&status); err != nil || status != "skipped" {
		t.Fatal(status, err)
	}
	if _, err := d.Exec("UPDATE ai_workflow_analyses SET status='running' WHERE agent_session_id=163"); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", `{"unchanged":true,"commit_sha":"not-proven"}`, "null"); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT status FROM ai_workflow_analyses WHERE agent_session_id=163").Scan(&status); err != nil || status != "failed" {
		t.Fatal(status, err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET no_push=false WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if err := submit("worker", doc, "null"); !errors.Is(err, errArguments) {
		t.Fatal(err)
	}
}
