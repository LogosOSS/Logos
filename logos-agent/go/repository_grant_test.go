package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

func repositoryPolicyFixture(t *testing.T) (database, *agentAPI) {
	t.Helper()
	d := securityDatabase(t)
	if _, err := d.Exec(`ALTER TABLE team_repositories
		ADD COLUMN verification_command text,
		ADD COLUMN agent_egress_hosts jsonb NOT NULL DEFAULT '[]'::jsonb,
		ADD COLUMN agent_egress_unrestricted boolean NOT NULL DEFAULT false,
		ADD COLUMN agent_may_comment boolean NOT NULL DEFAULT false;
		ALTER TABLE agent_sessions ADD COLUMN egress_token_hash text;
		INSERT INTO team_repositories(team_id,repo_slug,agent_enabled)
		VALUES(1,'owner/project',true),(1,'owner/disabled',false);
		INSERT INTO agent_sessions(worker_id,team_repository_id,repo_slug,status)
		VALUES('runner',1,'owner/project','running')`); err != nil {
		t.Fatal(err)
	}
	api := registeredPolicyAPI(t, d)
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	return d, api
}

func TestRepositoryPolicyDefaults(t *testing.T) {
	d, api := repositoryPolicyFixture(t)
	for _, tc := range []struct {
		name, raw string
		hosts     []any
	}{
		{"array", `["packages.example"]`, []any{"packages.example"}},
		{"encoded array", `"[\"packages.example\"]"`, []any{"packages.example"}},
		{"empty", `[]`, []any{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := d.Exec("UPDATE team_repositories SET agent_egress_hosts=$1::jsonb WHERE id=1", tc.raw); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/repositories", nil))
			var rows []map[string]any
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows) != 1 || rows[0]["repo_slug"] != "owner/project" {
				t.Fatal("expected one enabled repository")
			}
			if !reflect.DeepEqual(rows[0]["agent_egress_hosts"], tc.hosts) || rows[0]["agent_egress_unrestricted"] != false {
				t.Error("unexpected repository permissions")
			}
			for _, check := range []struct{ op, body, field string }{
				{"egress_grant", `{"session_id":1}`, ""},
				{"sandbox_permissions", `{"link_id":1,"repo_slug":"Owner/Project"}`, "agent_egress_"},
			} {
				rec := httptest.NewRecorder()
				api.ServeHTTP(rec, request("/worker/v1/store/"+check.op, check.body))
				var result map[string]any
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || !reflect.DeepEqual(result[check.field+"hosts"], tc.hosts) || result[check.field+"unrestricted"] != false {
					t.Errorf("%s returned unexpected policy, status %d", check.op, rec.Code)
				}
			}
		})
	}
}

func TestMalformedRepositoryHosts(t *testing.T) {
	d, api := repositoryPolicyFixture(t)
	if _, err := d.Exec(`INSERT INTO team_repositories(team_id,repo_slug,agent_enabled,agent_egress_hosts)
        VALUES(1,'owner/healthy',true,'["healthy.example"]')`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, text string }{
		{"scalar", "true"},
		{"null element", `["packages.example",null]`},
		{"non-string", `["packages.example",42]`},
		{"plain text", "packages.example"},
		{"invalid array", "["},
		{"extra encoding", `"[]"`},
		{"escaped NUL", `["packages.example\u0000"]`},
		{"numeric overflow", `[1e1000000]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := d.Exec("UPDATE team_repositories SET agent_egress_hosts=to_jsonb($1::text), agent_egress_unrestricted=true WHERE id=1", tc.text); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/repositories", nil))
			var rows []map[string]any
			if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &rows) != nil || len(rows) != 2 || !reflect.DeepEqual(rows[1]["agent_egress_hosts"], []any{"healthy.example"}) {
				t.Errorf("malformed host list affected repository listing, status %d", rec.Code)
			}
			grant, err := d.grant(t.Context(), fixtureWorker, 1)
			if err == nil && (grant.Unrestricted || len(grant.Hosts) > 0) {
				t.Fatal("invalid text granted access")
			}
		})
	}
}

func TestWorkerRouteOwnership(t *testing.T) {
	d := workerReplayDatabase(t)
	if _, err := d.Exec(`ALTER TABLE agent_sessions ADD COLUMN egress_token_hash text;
		ALTER TABLE team_repositories ADD COLUMN agent_egress_hosts jsonb, ADD COLUMN agent_egress_unrestricted boolean;
		UPDATE agent_sessions SET status='starting',worker_id='other',egress_token_hash='fixture'`); err != nil {
		t.Fatal(err)
	}
	api := registeredPolicyAPI(t, d)
	post := func(op, body string, want int) {
		t.Helper()
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, request("/worker/v1/store/"+op, body))
		if rec.Code != want {
			t.Errorf("%s returned %d, want %d", op, rec.Code, want)
		}
	}
	operations := []string{"get_session", "egress_grant", "analysis_checkout_key", "fleet_configuration_key"}
	const sid = `{"session_id":1}`
	now := time.Now().Unix()
	change := fmt.Sprintf(`{"_request_id":%q,"_issued_at":%d,"session_id":1,"target":"running"}`, fixtureID, now)
	for _, op := range operations {
		post(op, sid, http.StatusNotFound)
	}
	post("transition_session", change, http.StatusNotFound)
	var status string
	if err := d.QueryRow("SELECT status FROM agent_sessions WHERE id=1").Scan(&status); err != nil || status != "starting" {
		t.Fatal("rejected transition changed session status", err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET worker_id=$1 WHERE id=1", fixtureWorker); err != nil {
		t.Fatal(err)
	}
	for _, op := range operations {
		post(op, sid, http.StatusOK)
	}
	post("transition_session", change, http.StatusOK)
	if err := d.QueryRow("SELECT status FROM agent_sessions WHERE id=1").Scan(&status); err != nil || status != "running" {
		t.Fatal("assigned worker could not start the session", err)
	}
}

func registeredPolicyAPI(t *testing.T, d database) *agentAPI {
	t.Helper()
	if _, err := d.Exec("ALTER TABLE agent_worker_registry ADD COLUMN environment text, ADD COLUMN installation_id uuid"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO agent_worker_registry(worker_id, environment, installation_id, last_contact, ready)
		VALUES ($1,'test',$2,now(),true)`, fixtureWorker, fixtureID); err != nil {
		t.Fatal(err)
	}
	return setup(t, d, "/unused")
}
