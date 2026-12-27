package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

type manualFixture struct {
	fixtureStore
	input manualSession
	actor string
	err   error
}

func (f *manualFixture) queueManual(_ context.Context, s manualSession, actor string) (int64, error) {
	f.input, f.actor = s, actor
	return 75, f.err
}
func (f *manualFixture) summaries(context.Context, *int64, string, *int64, int64) ([]json.RawMessage, error) {
	return []json.RawMessage{json.RawMessage(`{"id":75,"status":"queued"}`)}, nil
}
func TestManualSessionAuthorizationAndInput(t *testing.T) {
	f := &manualFixture{}
	api := setup(t, f, "/unused")
	run := func(body string, want int) {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("POST", "/sessions", strings.NewReader(body)))
		if w.Code != want {
			t.Fatal(w.Code, w.Body)
		}
	}
	body := `{"workspace_id":"42","task":"update docs","screenshot_paths":["/settings"],"memory_override_mb":512}`
	run(body, 401)
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	run(body, 202)
	if !f.input.OpenPR || f.actor != "dev" || *f.input.Memory != 512 || f.input.Workspace != 42 || f.input.Paths[0] != "/settings" {
		t.Fatal(f)
	}
	f.err = sessionRejection{409, "Changed settings"}
	run(body, 409)
	for _, bad := range []string{`{"workspace_id":3,"task":"short"}`, `{"task":"valid description"}`, `{"workspace_id":3,"task":"valid task","screenshot_paths":["//other"]}`, `{"workspace_id":3,"task":"valid task","memory_override_mb":"1024"}`, `{"workspace_id":3,"task":"valid task","memory_override_mb":1024.0}`, `{"workspace_id":3,"task":"valid task","open_pull_request":null}`} {
		run(bad, 422)
	}
}
func testManualSessionSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("LOGOS_INTERNAL_SECRET", "secret")
	t.Setenv("LOGOS_AGENT_REMOTE_NETWORK", "test-bridge")
	_, err := d.Exec(`CREATE TEMP SEQUENCE manual_session_seq START 1000;
 ALTER TABLE agent_sessions ALTER COLUMN id SET DEFAULT nextval('manual_session_seq');
 ALTER TABLE team_repositories ADD COLUMN repo_url text,ADD COLUMN agent_instructions text;
 UPDATE team_repositories SET agent_enabled=true,repo_url='https://git.example/owner/project.git',repo_slug='Owner/Project',branch='work',verification_command='make check',agent_instructions='Use the fixture.' WHERE id=1;
 UPDATE agent_worker_registry SET last_contact=now(),ready=true;
 DELETE FROM agent_inference_settings;`)
	if err != nil {
		t.Fatal(err)
	}
	w, err := d.createWorkspace(ctx, "manual-fixture", "main", "operator")
	if err != nil {
		t.Fatal(err)
	}
	input := manualSession{Workspace: w.ID, Task: "Update fixture docs", Paths: []string{}, OpenPR: true}
	expect := func(code int) {
		t.Helper()
		_, err := d.queueManual(ctx, input, "operator")
		var refusal sessionRejection
		if !errors.As(err, &refusal) || refusal.code != code {
			t.Fatalf("expected %d, got %v", code, err)
		}
	}
	input.Deploy = true
	expect(400)
	input.Deploy = false
	input.NoPush = true
	expect(400)
	input.OpenPR = false
	tooBig := int64(8000)
	input.Memory = &tooBig
	expect(422)
	input.Memory = nil
	wrong := "wrong-model"
	input.Model = &wrong
	expect(400)
	input.Model = nil
	id, err := d.queueManual(ctx, input, "operator")
	if err != nil {
		t.Fatal(err)
	}
	repo := int64(1)
	input.Repository = &repo
	expect(409)
	if _, err := d.Exec("UPDATE agent_sessions SET status='succeeded' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	input.Paths = []string{"/"}
	input.NoPush = false
	expect(400)
	input.Paths = []string{}
	linked, err := d.queueManual(ctx, input, "operator")
	if err != nil {
		t.Fatal(err)
	}
	var task, branch string
	var priv bool
	var pin sql.NullInt64
	if err := d.QueryRow("SELECT s.task,w.base_branch,s.no_push,s.inference_provider_id FROM agent_sessions s JOIN agent_workspaces w ON w.id=s.workspace_id WHERE s.id=$1", linked).Scan(&task, &branch, &priv, &pin); err != nil || branch != "work" || priv || pin.Valid || !strings.Contains(task, "make check") || !strings.HasSuffix(task, "Repository instructions:\nUse the fixture.") {
		t.Fatal(branch, task, err)
	}
	model, base := "model", "https://cloud.example/v1"
	pid, mid := 10, 7
	if err := d.saveSelection(ctx, selection{Mode: "cloud", Model: &model, ProviderID: &pid, ModelID: &mid, base: &base}, "operator"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("DELETE FROM team_privacy_providers WHERE provider_id=10"); err != nil {
		t.Fatal(err)
	}
	expect(409)
	if _, err := d.Exec("INSERT INTO team_privacy_providers VALUES(1,10)"); err != nil {
		t.Fatal(err)
	}
	cloud, err := d.queueManual(ctx, input, "operator")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT inference_provider_id FROM agent_sessions WHERE id=$1", cloud).Scan(&pin); err != nil || pin.Int64 != 10 {
		t.Fatal(pin, err)
	}
	if _, err := d.Exec("UPDATE team_repositories SET agent_enabled=false WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	expect(404)
}
