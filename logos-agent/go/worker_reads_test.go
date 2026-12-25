package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

type readFixture struct {
	fixtureStore
	readErr error
}

func (s readFixture) workerRead(context.Context, string, string, map[string]any) (json.RawMessage, error) {
	return json.RawMessage("12"), s.readErr
}

func TestWorkerReadRoutes(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	for _, tt := range []struct {
		op, body string
		err      error
		code     int
	}{
		{"reserved_memory_mb", `{"default_mb":42}`, nil, 200},
		{"agent_key_id", "[]", nil, 422}, {"get_controls", "{}{}", nil, 422}, {"unknown", "{}", nil, 404}, {"create_session", "{}", nil, 404},
		{"get_workspace", "{}", errWorkspaceOwner, 404}, {"session_memory_mb", "{}", errNotAssigned, 404},
		{"get_instructions", `{"bogus":true}`, errArguments, 422},
	} {
		api.store = readFixture{readErr: tt.err}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/store/"+tt.op, tt.body))
		if w.Code != tt.code {
			t.Fatal(tt.op, w.Code, w.Body)
		}
	}
}
func testWorkerReadSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	_, err := d.Exec(`CREATE TEMP TABLE agent_controls(id int, mode text,mode_reason text,max_parallel int,session_memory_mb int,comments_scanned_at timestamptz,updated_by text,updated_at timestamptz);
	CREATE TEMP TABLE agent_instructions(id int,house_rules text,environment_notes text,updated_by text,updated_at timestamptz);
	CREATE TEMP TABLE agent_workspaces(id int,name text);
	CREATE TEMP TABLE api_keys(id int,internal_service text,is_active bool);
	CREATE TEMP TABLE models(id int,name text);CREATE TEMP TABLE model_provider(model_id int,provider_id int);
	CREATE TEMP TABLE providers(id int,provider_type text,reserved bool);CREATE TEMP TABLE model_aliases(model_id int,alias text);
	INSERT INTO api_keys VALUES(4,'agent',true);
	INSERT INTO models VALUES(7,'model');
	INSERT INTO model_provider VALUES(7,8),(7,9),(7,10);
	INSERT INTO providers VALUES(8,'logosnode',false),(9,'logosnode',true),(10,'cloud',false);
	INSERT INTO model_aliases VALUES(7,'short');
	INSERT INTO agent_workspaces VALUES(12,'space');
	INSERT INTO agent_controls(id,mode) VALUES(1,'paused');
	ALTER TABLE agent_sessions ADD COLUMN workspace_id int DEFAULT 12, ADD COLUMN inference_provider_id int,
	ADD COLUMN memory_mb int, ADD COLUMN trigger_ref text, ADD COLUMN trigger_title text, ADD COLUMN branch_name text, ADD COLUMN reply_target text;
	UPDATE agent_sessions SET trigger_ref='task',branch_name='main',memory_mb=1024,reply_target='target' WHERE id=1;
	INSERT INTO agent_sessions(id,worker_id,status,workspace_id) VALUES(3,'other','running',21)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		op, args, contains string
		want               error
	}{
		{"agent_key_id", "{}", "4", nil}, {"reachable_deployments", "{}", `"provider_id":8`, nil}, {"get_controls", "{}", `"mode":"paused"`, nil},
		{"get_instructions", "{}", "null", nil}, {"has_waiting_remote_sessions", "{}", "false", nil},
		{"reserved_memory_mb", `{"default_mb":128}`, "1152", nil}, {"attempts_for_trigger", `{"ref":"task"}`, "1", nil},
		{"attempts_for_trigger", `{"ref":""}`, "0", nil}, {"session_is_starting", `{"session_id":1}`, "false", nil},
		{"session_is_starting", `{"session_id":3}`, "", errNotAssigned}, {"session_memory_mb", `{"session_id":1}`, "1024", nil},
		{"get_workspace", `{"workspace_id":12}`, `"name":"space"`, nil}, {"get_workspace", `{"workspace_id":21}`, "", errWorkspaceOwner},
		{"last_session_branch", `{"workspace_id":12,"before_session_id":2}`, `"main"`, nil},
		{"sessions_owing_a_reply", `{"max_attempts":42}`, "[]", nil}, {"reserved_memory_mb", "{}", "", errArguments},
		{"reserved_memory_mb", `{"default_mb":"bad"}`, "", errArguments}, {"agent_key_id", `{"ignored":12}`, "", errArguments},
	} {
		var args map[string]any
		decoder := json.NewDecoder(strings.NewReader(tc.args))
		decoder.UseNumber()
		if err := decoder.Decode(&args); err != nil {
			t.Fatal(err)
		}
		res, err := d.workerRead(ctx, "worker", tc.op, args)
		if !errors.Is(err, tc.want) || !strings.Contains(string(res), tc.contains) {
			t.Errorf("%s: %s %v", tc.op, res, err)
		}
		if tc.op == "reachable_deployments" && strings.Contains(string(res), `"provider_id":9`) {
			t.Fatal("reserved model returned")
		}
	}
}
