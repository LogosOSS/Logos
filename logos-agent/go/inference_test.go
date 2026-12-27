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

func TestProviderCoordinates(t *testing.T) {
	for _, v := range []string{"https://one", "https://api.providers.example:8080/v1/", "https://[::1]:443", "https://127.0.0.1/"} {
		if !validProviderURL(v) {
			t.Error("valid provider URL refused", v)
		}
	}
	for _, v := range []string{"http://example", "https://user@example.com", "https://api_host", "https://127.00.0.1", "https://[bad]", "https://server:0", "https://host:99999", "https://host:", "https://example.2", "https://host/x", "https://host/v1?q=3", "https://host/v1#x", "https://host/%76%31", "https://host\\."} {
		if validProviderURL(v) {
			t.Error("invalid provider URL accepted", v)
		}
	}
	t.Setenv("LOGOS_AGENT_REMOTE_NETWORK", "logos-agent-net")
	if remoteConfigured() {
		t.Fatal("remote network shared with local session")
	}
}

type modelFixture struct {
	fixtureStore
	s selection
}

func (f *modelFixture) localModels(context.Context) localPolicy {
	return localPolicy{Offered: []string{"Model"}, Default: "Model", OK: true, names: map[string]string{"alias": "Model"}}
}
func (f *modelFixture) cloudChoices(context.Context) ([]cloudChoice, error) {
	return []cloudChoice{{3, "provider", 5, "external", "https://private-name.example"}}, nil
}
func (f *modelFixture) inferenceSelection(context.Context) (selection, error) { return f.s, nil }
func (f *modelFixture) saveSelection(_ context.Context, s selection, _ string) error {
	f.s = s
	return nil
}
func TestOperatorInferenceSelection(t *testing.T) {
	fixture := &modelFixture{s: selection{Mode: "local"}}
	api := setup(t, fixture, "/unused")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "1")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "1")
	for _, tt := range []struct {
		path, method, body, contains string
		status                       int
	}{
		{"/models", "GET", "", `"models":["Model"]`, 200},
		{"/inference-settings", "GET", "", `"cloud_selection_valid":true`, 200},
		{"/inference-settings", "PUT", `{"mode":"local","model":"alias"}`, `"model":"Model"`, 200},
		{"/inference-settings", "PUT", `{"mode":"cloud","provider_id":3,"model_id":5}`, `"model":"external"`, 200},
		{"/inference-settings", "PUT", `{"mode":"local","provider_id":3}`, "Remote deployment IDs", 400},
		{"/inference-settings", "PUT", `{"mode":"cloud","provider_id":"3","model_id":5}`, "Invalid inference settings", 422},
		{"/inference-settings", "PUT", `{"mode":"cloud","provider_id":3,"model_id":5,"model":"different"}`, "approved", 400},
		{"/inference-settings", "PUT", `{"mode":"local","model":"unknown"}`, "locally served", 400},
		{"/inference-settings", "POST", `{}`, "Method Not Allowed", 405},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body)))
		if w.Code != tt.status || !strings.Contains(w.Body.String(), tt.contains) || strings.Contains(w.Body.String(), "private-name") {
			t.Fatal(tt.path, w.Code, w.Body)
		}
	}
}
func testInferenceSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("LOGOS_INTERNAL_SECRET", "secret")
	t.Setenv("LOGOS_AGENT_REMOTE_NETWORK", "remote-bridge")
	if _, err := d.Exec(`ALTER TABLE providers ADD COLUMN name text,ADD COLUMN cloud_provider_type text,ADD COLUMN base_url text,
		ADD COLUMN api_key text,ADD COLUMN auth_name text,ADD COLUMN auth_format text;
		ALTER TABLE model_provider ADD COLUMN api_key text;
		ALTER TABLE team_repositories ADD COLUMN automatic_workflow_analysis bool DEFAULT false;
		CREATE TEMP TABLE team_privacy_providers(team_id int,provider_id int);
		CREATE TEMP TABLE ai_workflow_analyses(agent_session_id int,team_repository_id int,team_id int,automatically_queued bool);
		CREATE TEMP TABLE agent_inference_settings(id int PRIMARY KEY,mode text,model text,provider_id int,model_id int,provider_base_url text,updated_by text,updated_at timestamptz);
		ALTER TABLE agent_sessions ADD COLUMN inference_grant_hash text,ADD COLUMN inference_client_tag text;
		UPDATE providers SET name='remote',cloud_provider_type='logos',base_url='https://cloud.example/v1',api_key='fixture-key' WHERE id=10;
		INSERT INTO agent_sessions(id,workspace_id,status,worker_id,team_repository_id,repo_slug,inference_provider_id,inference_model_id,model,inference_base_url,no_push)
			VALUES(50,30,'starting','worker',1,'Owner/Project',10,7,'model','https://cloud.example/v1',true);
		INSERT INTO team_privacy_providers VALUES(1,10)`); err != nil {
		t.Fatal(err)
	}
	local := d.localModels(ctx)
	if !local.OK || local.Default != "model" || local.names["short"] != "model" {
		t.Fatal(local)
	}
	initial, err := d.inferenceSelection(ctx)
	if err != nil || initial.Mode != "local" {
		t.Fatal(initial, err)
	}
	choices, err := d.cloudChoices(ctx)
	if err != nil || len(choices) != 1 || choices[0].ProviderID != 10 {
		t.Fatal(choices, err)
	}
	c := choices[0]
	saved := selection{Mode: "cloud", Model: &c.Model, ProviderID: &c.ProviderID, ModelID: &c.ModelID, base: &c.base}
	if err := d.saveSelection(ctx, saved, "test"); err != nil {
		t.Fatal(err)
	}
	selected, err := d.inferenceSelection(ctx)
	if err != nil || !selected.matches(c) {
		t.Fatal(selected, err)
	}
	n := 0
	run := func(worker, op, args string) (json.RawMessage, error) {
		t.Helper()
		n++
		raw := fmt.Sprintf(`{"_request_id":"b0000000-0000-4000-8000-%012x","_issued_at":%d,%s}`, n, time.Now().Unix(), args)
		call, err := decodeWrite(strings.NewReader(raw), op)
		if err != nil {
			t.Fatal(err)
		}
		res, _, err := d.write(ctx, worker, call)
		return res, err
	}
	if _, err := assignedPin(ctx, d, "other", 50); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		sql     string
		allowed bool
	}{
		{"SELECT 1", true},
		{"UPDATE team_repositories SET agent_enabled=false", false},
		{"UPDATE agent_sessions SET trigger_kind='analysis' WHERE id=50", false},
		{"INSERT INTO ai_workflow_analyses VALUES(50,1,1,false)", true},
		{"UPDATE ai_workflow_analyses SET automatically_queued=true", false},
		{"UPDATE team_repositories SET automatic_workflow_analysis=true", true},
		{"UPDATE providers SET auth_format='unsupported' WHERE id=10", false},
		{"UPDATE providers SET auth_format='Bearer {}' WHERE id=10", true},
		{"DELETE FROM team_privacy_providers", false},
	} {
		if _, err := d.Exec(tc.sql); err != nil {
			t.Fatal(err)
		}
		ok, err := assignedPin(ctx, d, "worker", 50)
		if err != nil || ok != tc.allowed {
			t.Fatal(tc.sql, ok, err)
		}
		result, err := run("worker", "set_agent_inference_grant", `"session_id":50,"digest":"fixture-digest"`)
		if err != nil || string(result) != fmt.Sprint(tc.allowed) {
			t.Fatal(tc.sql, string(result), err)
		}
	}
	if _, err := d.Exec("UPDATE agent_sessions SET inference_client_tag='old' WHERE id=50"); err != nil {
		t.Fatal(err)
	}
	res, err := run("worker", "clear_agent_inference_client_tag", `"session_id":50`)
	if err != nil || string(res) != "null" {
		t.Fatal(string(res), err)
	}
	var empty bool
	if err := d.QueryRow("SELECT inference_client_tag IS NULL FROM agent_sessions WHERE id=50").Scan(&empty); err != nil || !empty {
		t.Fatal(empty, err)
	}
	if _, err := run("other", "clear_agent_inference_client_tag", `"session_id":50`); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
}
