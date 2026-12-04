package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func testAdmissionSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`ALTER TABLE agent_sessions ADD COLUMN inference_base_url text,ADD COLUMN open_pull_request bool,ADD COLUMN deploy_to_dev bool,
		ADD COLUMN screenshot_paths jsonb,ADD COLUMN no_push bool,ADD COLUMN reaction_target text,ADD COLUMN repo_url text,
		ADD COLUMN verification_command text,ADD COLUMN repo_base_branch text;
		INSERT INTO agent_workspaces VALUES(30,'manual'),(31,'automatic'),(32,'shared branch');
		INSERT INTO agent_sessions(id,workspace_id,status,branch_name,trigger_ref) VALUES
		(30,30,'queued','topic',NULL),(31,31,'queued','trigger','pull:2'),(32,32,'queued','topic',NULL);`); err != nil {
		t.Fatal(err)
	}
	n := 0
	take := func(owner string, sid int, extra string) (json.RawMessage, int64, error) {
		t.Helper()
		n++
		raw := fmt.Sprintf(`{"_request_id":"20000000-0000-4000-8000-%012x","_issued_at":%d,"session_id":%d%s}`, n, time.Now().Unix(), sid, extra)
		call, err := decodeWrite(strings.NewReader(raw), "claim_session")
		if err != nil {
			t.Fatal(err)
		}
		res, notify, err := d.write(ctx, owner, call)
		if err == nil {
			resumed, again, e := d.write(ctx, owner, call)
			var original, replayed any
			if e != nil || again != 0 || json.Unmarshal(res, &original) != nil || json.Unmarshal(resumed, &replayed) != nil {
				t.Fatal("claim receipt", again, e)
			}
			a, _ := json.Marshal(original)
			b, _ := json.Marshal(replayed)
			if string(a) != string(b) {
				t.Fatal("claim replay differs")
			}
		}
		return res, notify, err
	}
	if _, _, err := take("other", 30, ""); !errors.Is(err, errStaleWorker) {
		t.Fatal(err)
	}
	if _, _, err := take("worker", 30, `,"memory_budget_mb":12`); !errors.Is(err, errArguments) {
		t.Fatal(err)
	}
	if row, _, err := take("worker", 30, `,"max_active":1`); err != nil || string(row) != "null" {
		t.Fatal(string(row), err)
	}
	if row, _, err := take("worker", 31, ""); err != nil || string(row) != "null" {
		t.Fatal("trigger preempted manual queue", string(row), err)
	}
	if row, _, err := take("worker", 30, `,"memory_mb":2048,"memory_budget_mb":2048,"legacy_default_mb":1024`); err != nil || string(row) != "null" {
		t.Fatal("budget", string(row), err)
	}
	peek, err := d.peek(ctx, map[string]any{"remote": true})
	if err != nil || string(peek) != "null" {
		t.Fatal(string(peek), err)
	}
	peek, err = d.peek(ctx, map[string]any{"include_triggered": false})
	if err != nil || !strings.Contains(string(peek), `"workspace_id":`) {
		t.Fatal(string(peek), err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET no_push=true WHERE id=30; UPDATE agent_sessions SET trigger_kind='review' WHERE id=32"); err != nil {
		t.Fatal(err)
	}
	peek, err = d.peek(ctx, map[string]any{"manual_jobs_only": true})
	if err != nil || !strings.Contains(string(peek), `"id":30`) {
		t.Fatal("manual queue", string(peek), err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET reply_target='issue-5' WHERE id=30"); err != nil {
		t.Fatal(err)
	}
	if r, _, err := take("worker", 30, `,"manual_jobs_only":true`); err != nil || string(r) != "null" {
		t.Fatal("changed session profile claimed", string(r), err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET reply_target=NULL WHERE id=30"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET trigger_kind='issue',trigger_ref='issue-12' WHERE id=30"); err != nil {
		t.Fatal(err)
	}
	if r, err := d.peek(ctx, map[string]any{"repository_jobs_only": true}); err != nil || !strings.Contains(string(r), `"id":30`) {
		t.Fatal("ordinary repository queue", string(r), err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET trigger_kind='unrecognized' WHERE id=30"); err != nil {
		t.Fatal(err)
	}
	if r, _, err := take("worker", 30, `,"repository_jobs_only":true`); err != nil || string(r) != "null" {
		t.Fatal("changed repository job claimed", string(r), err)
	}
	if _, err := d.Exec("UPDATE agent_sessions SET trigger_kind=NULL,trigger_ref=NULL WHERE id=30"); err != nil {
		t.Fatal(err)
	}
	row, notify, err := take("worker", 30, `,"max_active":10,"memory_mb":1024,"memory_budget_mb":8192,"legacy_default_mb":512`)
	var session map[string]any
	if err != nil || notify != 30 || json.Unmarshal(row, &session) != nil || session["worker_id"] != "worker" || session["status"] != "starting" || session["memory_mb"] != float64(1024) {
		t.Fatal(string(row), notify, err)
	}
	if row, _, err := take("worker", 32, ""); err != nil || string(row) != "null" {
		t.Fatal("shared branch was admitted", string(row), err)
	}
	if row, _, err := take("worker", 31, ""); err != nil || string(row) == "null" {
		t.Fatal("automatic session was not admitted", string(row), err)
	}
}
