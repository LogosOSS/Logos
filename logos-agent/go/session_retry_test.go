package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type retryFixture struct{ manualFixture }

func (f *retryFixture) operatorRetry(_ context.Context, id int64, by string) (int64, error) {
	f.actor = by
	return id + 1, f.err
}
func TestOperatorRetryKeepsStatusAndAuthority(t *testing.T) {
	f := &retryFixture{}
	api := setup(t, f, "/unused")
	run := func(code int) {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/7/retry", nil))
		if w.Code != code {
			t.Fatal(w.Code, w.Body)
		}
	}
	run(401)
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	run(202)
	f.err = sessionRejection{409, "session still running"}
	run(409)
	if f.actor != "dev" {
		t.Fatal(f.actor)
	}
}
func testRetriesSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	_, err := d.Exec(`ALTER TABLE team_repositories ADD COLUMN paths jsonb DEFAULT '[]';
 ALTER TABLE ai_workflow_analyses ADD COLUMN id bigserial,ADD COLUMN source text,ADD COLUMN started_at timestamptz,ADD COLUMN finished_at timestamptz,ADD COLUMN error text,ADD COLUMN status text,ADD COLUMN commit_sha text;
 CREATE UNIQUE INDEX temp_active_analysis ON ai_workflow_analyses(team_repository_id) WHERE status IN ('queued','running');
 UPDATE team_repositories SET agent_enabled=true,automatic_workflow_analysis=false WHERE id=1;
 INSERT INTO agent_workspaces(id,name) VALUES(161,'retry-workspace');
 INSERT INTO agent_sessions(id,workspace_id,task,model,status,created_by,open_pull_request,deploy_to_dev,screenshot_paths,no_push,trigger_kind,trigger_ref,branch_name,priority,repo_slug,team_repository_id,repo_base_branch,memory_override_mb,inference_provider_id,inference_model_id,inference_base_url,worker_id,finished_at)
 VALUES(163,161,'the task','model','failed','operator',false,true,'["/dev"]',true,'issue','retry-ref','review-branch',80,'Owner/Project',1,'main',512,10,7,'https://cloud.example/v1','worker',now())`)
	if err != nil {
		t.Fatal(err)
	}
	read := func(owner string) string {
		data, err := d.workerRead(ctx, owner, "sessions_owing_a_replacement", map[string]any{"max_attempts": "3", "since": "2024-01-01T00:00:00Z"})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if !strings.Contains(read("worker"), "retry-ref") || strings.Contains(read("unassigned"), "retry-ref") {
		t.Fatal("replacement view lost worker scope")
	}
	seq := 0
	rpc := func(op, owner string, id int64, extra string) (json.RawMessage, error) {
		seq++
		body := fmt.Sprintf(`{"_request_id":"00000000-cc90-4001-8000-%012x","_issued_at":%d,"session_id":%d,%s}`, seq, time.Now().Unix(), id, extra)
		call, err := decodeWrite(strings.NewReader(body), op)
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := d.write(ctx, owner, call)
		return result, err
	}
	if _, err := rpc("retry_session", "other", 163, `"note":"test"`); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
	data, err := rpc("retry_session", "worker", 163, `"note":"Try again"`)
	var next int64
	if err != nil || json.Unmarshal(data, &next) != nil || next <= 163 {
		t.Fatal(string(data), err)
	}
	again, err := rpc("retry_session", "worker", 163, `"note":"second sweep"`)
	if err != nil || string(again) != string(data) {
		t.Fatal(string(again), err)
	}
	if strings.Contains(read("worker"), "retry-ref") {
		t.Fatal("successor still owed")
	}
	var task, path, base string
	var priv, publish, deploy bool
	var pin, ram int
	if err := d.QueryRow("SELECT task,screenshot_paths::text,no_push,open_pull_request,deploy_to_dev,inference_provider_id,memory_override_mb,inference_base_url FROM agent_sessions WHERE id=$1", next).Scan(&task, &path, &priv, &publish, &deploy, &pin, &ram, &base); err != nil || task != "Try again\n\nthe task" || path != "[]" || !priv || publish || deploy || pin != 10 || ram != 512 || base != "https://cloud.example/v1" {
		t.Fatal(task, path, priv, pin, ram, base, err)
	}
	if _, err := d.operatorRetry(ctx, next, "operator"); err == nil {
		t.Fatal("queued retry accepted")
	}
	manual, err := d.operatorRetry(ctx, 163, "operator")
	if err != nil || manual == next {
		t.Fatal(manual, err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET status='failed' WHERE id=$1 OR id=$2", manual, next); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET trigger_kind='analysis',trigger_ref='analysis-ref' WHERE id=163"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("INSERT INTO ai_workflow_analyses(team_id,team_repository_id,status,automatically_queued,agent_session_id) VALUES(1,1,'running',true,163)"); err != nil {
		t.Fatal(err)
	}
	blocked, err := rpc("retry_session", "worker", 163, `"note":"auto"`)
	if err != nil || string(blocked) != "null" {
		t.Fatal(string(blocked), err)
	}
	analysisID, err := d.operatorRetry(ctx, 163, "operator")
	if err != nil {
		t.Fatal(err)
	}
	var state string
	var auto bool
	if err := d.QueryRow("SELECT status,automatically_queued FROM ai_workflow_analyses WHERE agent_session_id=$1", analysisID).Scan(&state, &auto); err != nil || auto || state != "queued" {
		t.Fatal(state, auto, err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET worker_id='worker' WHERE id=$1", analysisID); err != nil {
		t.Fatal(err)
	}
	if _, err := rpc("mark_analysis_failed", "other", analysisID, `"error":"message"`); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET status='finalizing',error='cancel_requested: fixture' WHERE id=$1", analysisID); err != nil {
		t.Fatal(err)
	}
	if _, err := rpc("mark_analysis_failed", "worker", analysisID, `"error":"late result"`); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT status FROM ai_workflow_analyses WHERE agent_session_id=$1", analysisID).Scan(&state); err != nil || state != "queued" {
		t.Fatal("changed a cancelled analysis", state, err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET status='queued',error=NULL WHERE id=$1", analysisID); err != nil {
		t.Fatal(err)
	}
	if _, err := rpc("mark_analysis_failed", "worker", analysisID, `"error":"message"`); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT status FROM ai_workflow_analyses WHERE agent_session_id=$1", analysisID).Scan(&state); err != nil || state != "failed" {
		t.Fatal(state, err)
	}
}
