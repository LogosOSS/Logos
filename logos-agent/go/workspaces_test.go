package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestOperatorWorkspaces(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	for _, tt := range []struct {
		method, path, body string
		err                error
		code               int
		contains           string
	}{
		{"GET", "/repositories", "", nil, 200, "[]"}, {"GET", "/workspaces", "", nil, 200, "[]"},
		{"POST", "/workspaces", `{"name":" Mÿ Feature "}`, nil, 201, `"name":"mÿ-feature"`},
		{"POST", "/workspaces", `{"name":"abc","base_branch":"feature"}`, nil, 201, `"base_branch":"feature"`},
		{"POST", "/workspaces", `{"name":" _ "}`, nil, 422, "alphanumeric"},
		{"POST", "/workspaces", `{"name":"abc","base_branch":null}`, nil, 422, "Invalid workspace"},
		{"POST", "/workspaces", `{"name":"abc"}`, sql.ErrNoRows, 409, "already exists"},
		{"DELETE", "/workspaces/abc", "", nil, 422, "Invalid workspace ID"},
		{"DELETE", "/workspaces/7", "", busyWorkspace(2), 409, "2 active"},
		{"DELETE", "/workspaces/7", "", sql.ErrNoRows, 404, "Workspace not found"},
		{"DELETE", "/workspaces/7", "", nil, 204, ""}, {"PUT", "/workspaces", "", nil, 405, "Method Not Allowed"},
		{"DELETE", "/workspaces/1/sub", "", nil, 404, "Not Found"},
	} {
		api.store = fixtureStore{tt.err}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body)))
		if w.Code != tt.code || !strings.Contains(w.Body.String(), tt.contains) {
			t.Fatal(tt.path, w.Code, w.Body)
		}
	}
}
func testWorkspacesSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`ALTER TABLE agent_workspaces ADD COLUMN base_branch text DEFAULT 'main',ADD COLUMN volume_name text DEFAULT 'logos_agent_ws_test',
		ADD COLUMN created_by text DEFAULT 'operator', ADD COLUMN created_at timestamptz NOT NULL DEFAULT now(),ADD COLUMN ephemeral boolean DEFAULT false,
		ADD COLUMN archived_at timestamptz,ADD PRIMARY KEY (id),ADD UNIQUE (name);
		CREATE TEMP SEQUENCE workspace_seq START WITH 100;
		ALTER TABLE agent_workspaces ALTER COLUMN id SET DEFAULT nextval('workspace_seq');
		ALTER TABLE team_repositories ADD COLUMN branch text,ADD COLUMN verification_command text;
		ALTER TABLE agent_worker_cleanup ADD UNIQUE(volume_name);
		UPDATE team_repositories SET agent_enabled=true,agent_may_comment=NULL;`); err != nil {
		t.Fatal(err)
	}
	first, err := d.createWorkspace(ctx, "project", "main", "operator")
	if err != nil || first.ID < 100 || !strings.HasPrefix(first.Volume, "logos_agent_ws_") {
		t.Fatal(first, err)
	}
	if _, err := d.createWorkspace(ctx, "project", "other", "someone"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE agent_workspaces SET archived_at=now() WHERE id=$1", first.ID); err != nil {
		t.Fatal(err)
	}
	revived, err := d.createWorkspace(ctx, "project", "feature", "someone")
	if err != nil || revived.ID != first.ID || revived.Volume != first.Volume || revived.CreatedBy != "operator" || revived.BaseBranch != "feature" {
		t.Fatal(revived, err)
	}
	rows, err := d.workspaces(ctx)
	if err != nil || len(rows) < 2 {
		t.Fatal(rows, err)
	}
	if err := d.deleteWorkspace(ctx, 12); err == nil {
		t.Fatal("deleted an occupied workspace")
	}
	if err := d.deleteWorkspace(ctx, revived.ID); err != nil {
		t.Fatal(err)
	}
	var cache string
	if err := d.QueryRow("SELECT cache_name FROM agent_worker_cleanup WHERE volume_name=$1", first.Volume).Scan(&cache); err != nil || cache != "logos_agent_cache_"+strings.TrimPrefix(first.Volume, "logos_agent_ws_") {
		t.Fatal(cache, err)
	}
	if err := d.deleteWorkspace(ctx, revived.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	testRepositoryListPermissions(t, d)
}

func testRepositoryListPermissions(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	for _, unrestricted := range []bool{false, true} {
		if _, err := d.Exec("UPDATE team_repositories SET agent_egress_unrestricted=$1 WHERE id=1", unrestricted); err != nil {
			t.Fatal(err)
		}
		raw, err := d.repositories(ctx)
		var repos []map[string]any
		if err != nil || json.Unmarshal(raw, &repos) != nil || len(repos) != 1 || repos[0]["branch"] != "main" || repos[0]["repo_slug"] != "Owner/Project" && repos[0]["repo_slug"] != "owner/project" {
			t.Fatal(string(raw), err)
		}
		if !reflect.DeepEqual(repos[0]["agent_egress_hosts"], []any{"packages.example"}) ||
			repos[0]["agent_egress_unrestricted"] != unrestricted || repos[0]["agent_may_comment"] != false {
			t.Fatalf("repository permissions for unrestricted=%t: %s", unrestricted, raw)
		}
		if _, ok := repos[0]["agent_instructions"]; ok {
			t.Fatal("private fields returned")
		}
	}
}
