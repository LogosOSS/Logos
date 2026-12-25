package main

import (
	"database/sql"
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
		UPDATE agent_controls SET mode='running' WHERE id=1;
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
	testFleetConfigurationAdmission(t, d, take)
	for _, remote := range []bool{false, true} {
		testManualPriorityRequiresEligibleProfile(t, d, take, remote)
	}
}

func testManualPriorityRequiresEligibleProfile(t *testing.T, d database, take func(string, int, string) (json.RawMessage, int64, error), remote bool) {
	t.Helper()
	if _, err := d.Exec(`INSERT INTO agent_workspaces VALUES (34,'linked'),(35,'automatic');
		INSERT INTO agent_sessions(id,workspace_id,status,repo_url,repo_slug,team_repository_id)
		VALUES (34,34,'queued','https://github.com/owner/project.git','Owner/Project',1);
		INSERT INTO agent_sessions(id,workspace_id,status,trigger_kind,trigger_ref)
		VALUES (35,35,'queued','issue','issue-35')`); err != nil {
		t.Fatal(err)
	}
	if remote {
		if _, err := d.Exec("UPDATE agent_sessions SET inference_provider_id=7 WHERE id IN (34,35)"); err != nil {
			t.Fatal(err)
		}
	}
	const options = `,"repository_jobs_only":true`
	if r, _, err := take("worker", 35, options); err != nil || string(r) != "null" {
		t.Fatal("automatic session bypassed eligible manual work", string(r), err)
	}
	// Deleting the repository link clears its foreign key but leaves the
	// original checkout URL and slug on queued manual sessions.
	if _, err := d.Exec("UPDATE agent_sessions SET team_repository_id=NULL WHERE id=34"); err != nil {
		t.Fatal(err)
	}
	peek, err := d.peek(t.Context(), map[string]any{"repository_jobs_only": true, "remote": remote})
	var selected struct{ ID int }
	if err != nil || json.Unmarshal(peek, &selected) != nil || selected.ID != 35 {
		t.Fatal("expected the eligible issue", string(peek), err)
	}
	if r, _, err := take("worker", 34, options); err != nil || string(r) != "null" {
		t.Fatal("unlinked session remained claimable", string(r), err)
	}
	if r, _, err := take("worker", 35, ""); err != nil || string(r) != "null" {
		t.Fatal("manual priority lost without a profile filter", string(r), err)
	}
	if r, notify, err := take("worker", 35, options); err != nil || notify != 35 || string(r) == "null" {
		t.Fatal("unlinked manual session blocked an unrelated issue", string(r), notify, err)
	}
	if _, err := d.Exec("DELETE FROM agent_sessions WHERE id IN (34,35); DELETE FROM agent_workspaces WHERE id IN (34,35)"); err != nil {
		t.Fatal(err)
	}
}

func testFleetConfigurationAdmission(t *testing.T, d database, take func(string, int, string) (json.RawMessage, int64, error)) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`INSERT INTO agent_workspaces VALUES(33,'fleet');
		INSERT INTO agent_sessions(id,workspace_id,status,trigger_ref,team_repository_id,deploy_to_dev,screenshot_paths)
		VALUES(33,33,'queued','security-fleet:1:33:configuration',1,false,'[]')`); err != nil {
		t.Fatal(err)
	}
	type profile struct {
		kind                string
		noPush, pullRequest bool
		slug, url           any
	}
	set := func(p profile) {
		t.Helper()
		if _, err := d.Exec(`UPDATE agent_sessions SET trigger_kind=$1,no_push=$2,open_pull_request=$3,
			repo_slug=$4,repo_url=$5 WHERE id=33`, p.kind, p.noPush, p.pullRequest, p.slug, p.url); err != nil {
			t.Fatal(err)
		}
	}
	params := map[string]any{"repository_jobs_only": true}
	const options = `,"repository_jobs_only":true`
	const slug, url = "Owner/Project", "https://github.com/owner/project.git"
	valid := profile{"security-fleet", true, false, slug, url}
	set(valid)
	peek, err := d.peek(ctx, params)
	if err != nil || !strings.Contains(string(peek), `"id":33`) {
		t.Fatalf("configuration checkout not selected: %s %v", peek, err)
	}
	// The profile must still be valid when the worker claims its earlier selection.
	for _, invalid := range []profile{
		{"security-analysis", true, false, slug, url},
		{"security-fix", false, true, slug, url},
		{"security-fleet", false, false, slug, url},
		{"security-fleet", true, false, slug, "https://github.com/owner/other.git"},
		{"security-fleet", true, false, nil, nil},
	} {
		set(invalid)
		if r, err := d.peek(ctx, params); err != nil || string(r) != "null" {
			t.Fatalf("selected %+v: %s %v", invalid, r, err)
		}
		if r, _, err := take("worker", 33, options); err != nil || string(r) != "null" {
			t.Fatalf("claimed %+v: %s %v", invalid, r, err)
		}
	}
	set(valid)
	raw, notify, err := take("worker", 33, options)
	var session map[string]any
	if err != nil || notify != 33 || json.Unmarshal(raw, &session) != nil || session["team_repository_id"] != float64(1) ||
		session["no_push"] != true || session["status"] != "starting" {
		t.Fatalf("configuration checkout not claimed: %s %d %v", raw, notify, err)
	}
	if _, err := d.Exec("DELETE FROM agent_events WHERE session_id=33; DELETE FROM agent_sessions WHERE id=33; DELETE FROM agent_workspaces WHERE id=33"); err != nil {
		t.Fatal(err)
	}
}

func admissionDatabase(t *testing.T) database {
	t.Helper()
	d := workerReplayDatabase(t)
	if _, err := d.Exec("INSERT INTO agent_worker_registry(worker_id,last_contact,ready) VALUES ($1,now(),true)", fixtureWorker); err != nil {
		t.Fatal(err)
	}
	return d
}

func TestStopAdmissionAfterSelection(t *testing.T) {
	for _, mode := range []string{"draining", "paused"} {
		t.Run(mode, func(t *testing.T) {
			d := admissionDatabase(t)
			ctx := t.Context()
			row, err := d.peek(ctx, map[string]any{"repository_jobs_only": true})
			if err != nil || !strings.Contains(string(row), `"id":1`) {
				t.Fatal("expected an eligible session before the mode change", string(row), err)
			}
			if _, err := d.Exec("UPDATE agent_controls SET mode=$1 WHERE id=1", mode); err != nil {
				t.Fatal(err)
			}
			call := replayCalls(t)
			workerClaim := call(1, "claim_session", `"repository_jobs_only":true,"max_active":1`)
			legacyClaim := call(2, "claim_session", "")
			checkBlocked := func(request workerWrite) {
				t.Helper()
				if result, notify, err := d.write(ctx, fixtureWorker, request); err != nil || notify != 0 || string(result) != "null" {
					t.Fatalf("unexpected claim result %s, notification %d, error %v", result, notify, err)
				}
			}
			checkBlocked(workerClaim)
			checkBlocked(legacyClaim)
			if _, err := d.Exec("UPDATE agent_controls SET mode='running' WHERE id=1"); err != nil {
				t.Fatal(err)
			}
			// A delayed retry must see the same refusal even after admission resumes.
			checkBlocked(workerClaim)
			fresh := call(3, "claim_session", `"repository_jobs_only":true,"max_active":1`)
			if _, notify, err := d.write(ctx, fixtureWorker, fresh); err != nil || notify != 1 {
				t.Fatal("fresh claim after resuming", notify, err)
			}
		})
	}
}

func TestAdmissionKeepsModeStableUntilCommit(t *testing.T) {
	d := admissionDatabase(t)
	ctx := t.Context()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	request := replayCalls(t)(1, "claim_session", `"max_active":1`)
	if _, notify, err := claim(ctx, tx, fixtureWorker, request.arguments); err != nil || notify != 1 {
		t.Fatal("claim", notify, err)
	}
	// Probe from a second connection without blocking the test on the first.
	const probe = "SELECT mode FROM agent_controls WHERE id=1 FOR NO KEY UPDATE SKIP LOCKED"
	var mode string
	if err := d.QueryRowContext(ctx, probe).Scan(&mode); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("operator could change mode during assignment", mode, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRowContext(ctx, probe).Scan(&mode); err != nil || mode != "running" {
		t.Fatal("operator could not change mode after commit", mode, err)
	}
}
