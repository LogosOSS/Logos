package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type listFixture struct{ fixtureStore }

func (listFixture) summaries(ctx context.Context, id *int64, status string, workspace *int64, limit int64) ([]json.RawMessage, error) {
	if id != nil && *id == 7 || id == nil && workspace != nil && *workspace == 12 && status == "running" && limit == 2 {
		return []json.RawMessage{json.RawMessage(`{"id":7,"status":"running"}`)}, nil
	}
	return []json.RawMessage{}, nil
}
func (listFixture) session(ctx context.Context, id int64) (sessionRef, error) {
	switch id {
	case 7:
		return sessionRef{Status: "queued"}, nil
	case 8:
		return sessionRef{Status: "failed", Owner: fixtureWorker}, nil
	default:
		return fixtureStore{}.session(ctx, id)
	}
}
func TestSessionListDetailAndCancel(t *testing.T) {
	api := setup(t, listFixture{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	for _, tt := range []struct {
		method, path string
		code         int
		contains     string
	}{
		{"GET", "/sessions?workspace_id=12&status=running&limit=2", 200, `[{"id":7`},
		{"GET", "/sessions", 200, "[]"}, {"GET", "/sessions/7", 200, `{"id":7`}, {"GET", "/sessions/99", 404, "Session not found"},
		{"GET", "/sessions?limit=501", 422, "limit"}, {"GET", "/sessions?workspace_id=bad", 422, "workspace"},
		{"POST", "/sessions/7/cancel", 200, `"cancelled":true`}, {"POST", "/sessions/8/cancel", 409, "failed"},
		{"GET", "/sessions/7/cancel", 405, "Method Not Allowed"}, {"POST", "/sessions/99/cancel", 404, "Session not found"},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(tt.method, tt.path, nil))
		if w.Code != tt.code || !strings.Contains(w.Body.String(), tt.contains) {
			t.Fatal(tt.path, w.Code, w.Body)
		}
	}
}
func testSessionListSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`CREATE TEMP TABLE teams(id int PRIMARY KEY,name text);
	INSERT INTO teams VALUES(1,'team');
	ALTER TABLE team_repositories ADD COLUMN team_id int DEFAULT 1;
	ALTER TABLE agent_sessions ADD COLUMN task text, ADD COLUMN model text, ADD COLUMN inference_model_id int,
		ADD COLUMN created_by text,ADD COLUMN created_at timestamptz DEFAULT now(),ADD COLUMN started_at timestamptz,
		ADD COLUMN finished_at timestamptz,ADD COLUMN exit_code int,ADD COLUMN error text,ADD COLUMN cost_usd numeric,
		ADD COLUMN memory_override_mb int,ADD COLUMN memory_peak_bytes bigint,ADD COLUMN subagent_count int,ADD COLUMN progress_percent int,
		ADD COLUMN progress_active_s int,ADD COLUMN progress_reported_at timestamptz,ADD COLUMN active_seconds float DEFAULT 0,
		ADD COLUMN active_since timestamptz,ADD COLUMN trigger_kind text,ADD COLUMN priority int DEFAULT 50,ADD COLUMN priority_reason text,ADD COLUMN environment_notes text;
	UPDATE agent_worker_registry SET last_contact=now(),ready=true,resources='{"memory":{"1":1234}}';
	INSERT INTO agent_events(id,session_id,ts,kind,payload) VALUES(10,1,'2026-01-01 01:00:00Z','capacity','{"decision":"pause"}'),(11,1,'2026-01-01 01:01:00Z','capacity','{"decision":"resume"}');
	INSERT INTO agent_sessions(id,workspace_id,status,worker_id) VALUES(4,12,'queued','worker');`); err != nil {
		t.Fatal(err)
	}
	id := int64(1)
	rows, err := d.summaries(ctx, &id, "", nil, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(len(rows), err)
	}
	var s map[string]any
	if err := json.Unmarshal(rows[0], &s); err != nil {
		t.Fatal(err)
	}
	if s["memory_current_bytes"] != float64(1234) || s["memory_peak_bytes"] != float64(1234) || s["paused_seconds"] != float64(60) || s["team_name"] != "team" {
		t.Fatal(s)
	}
	for _, k := range []string{"egress_token_hash", "reply_target", "inference_base_url"} {
		if _, present := s[k]; present {
			t.Errorf("unexpected summary key %s", k)
		}
	}
	if _, err := d.Exec(`UPDATE agent_sessions SET created_at=now()+interval '1 hour' WHERE id=4`); err != nil {
		t.Fatal(err)
	}
	rows, err = d.summaries(ctx, nil, "", nil, 1)
	if err != nil || len(rows) != 1 || json.Unmarshal(rows[0], &s) != nil || s["status"] == "queued" {
		t.Fatalf("new queued session displaced active work: %s, %v", rows, err)
	}
	workspace := int64(12)
	rows, err = d.summaries(ctx, nil, "queued", &workspace, 1)
	if err != nil || len(rows) != 1 {
		t.Fatal(len(rows), err)
	}
	for _, expected := range []bool{true, false} {
		got, err := d.cancelQueued(ctx, 4)
		if got != expected || err != nil {
			t.Fatal(got, err)
		}
	}
	var count int
	if err := d.QueryRow("SELECT count(*) FROM agent_events WHERE session_id=4 AND kind='status' AND payload->>'status'='cancelled'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestAssignedSessionCancellationWaitsForOwner(t *testing.T) {
	api := setup(t, unavailableFixture{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	cancel := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("POST", "/sessions/8/cancel", nil))
		return w
	}
	if w := cancel(); w.Code != 503 {
		t.Fatal(w.Code, w.Body)
	}
	api.store = fixtureStore{}
	for _, tc := range []struct {
		status, body string
		want         int
	}{
		{"200", "true", 200}, {"200", "false", 409}, {"200", "unknown", 500}, {"503", "private detail", 503},
	} {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- cancel() }()
		deadline := time.Now().Add(2 * time.Second)
		var commands []workerCommand
		for len(commands) == 0 && time.Now().Before(deadline) {
			commands = api.commands.take(fixtureWorker)
			time.Sleep(time.Millisecond)
		}
		if len(commands) != 1 || commands[0].Operation != "cancel" || commands[0].Arguments["session_id"] != int64(8) {
			t.Fatal(commands)
		}
		ack := httptest.NewRecorder()
		api.ServeHTTP(ack, request("/worker/v1/replies/"+commands[0].ID+"?code="+tc.status, tc.body))
		if ack.Code != 200 {
			t.Fatal(ack.Code, ack.Body)
		}
		if w := <-done; w.Code != tc.want || strings.Contains(w.Body.String(), "private detail") {
			t.Fatal(tc, w.Code, w.Body)
		}
	}
}
