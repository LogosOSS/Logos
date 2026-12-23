package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// TEMP tables belong to a single connection. Use the existing per-test schema
// so concurrent transactions can see the same sessions, events and receipts.
func workerReplayDatabase(t *testing.T) database {
	t.Helper()
	d := securityDatabase(t)
	_, err := d.Exec(`CREATE TABLE teams(id integer PRIMARY KEY, name text);
		CREATE TABLE agent_events(id bigserial PRIMARY KEY, session_id bigint, ts timestamptz DEFAULT now(), kind text, payload jsonb);
		ALTER TABLE agent_sessions ADD COLUMN model text, ADD COLUMN inference_provider_id int,
			ADD COLUMN inference_model_id int, ADD COLUMN inference_base_url text, ADD COLUMN branch_name text,
			ADD COLUMN created_at timestamptz DEFAULT now(), ADD COLUMN started_at timestamptz, ADD COLUMN finished_at timestamptz,
			ADD COLUMN exit_code int, ADD COLUMN container_id text, ADD COLUMN reply_target jsonb, ADD COLUMN reaction_target jsonb,
			ADD COLUMN environment_notes text, ADD COLUMN repo_base_branch text, ADD COLUMN push_repo_slug text,
			ADD COLUMN memory_mb int, ADD COLUMN memory_override_mb int, ADD COLUMN memory_peak_bytes bigint,
			ADD COLUMN subagent_count int, ADD COLUMN progress_percent int, ADD COLUMN progress_active_s int,
			ADD COLUMN progress_reported_at timestamptz, ADD COLUMN active_seconds float DEFAULT 0, ADD COLUMN active_since timestamptz,
			ADD COLUMN tokens_in int, ADD COLUMN tokens_out int, ADD COLUMN cost_usd numeric;
		INSERT INTO agent_controls(id,mode) VALUES (1,'running');
		INSERT INTO agent_workspaces(name) VALUES ('replay');
		INSERT INTO agent_sessions(workspace_id,status,trigger_kind,trigger_ref,no_push) VALUES (1,'queued','issue','issue:1',true)`)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Hold the receipt locks until PostgreSQL confirms that both writers have
// entered separate transactions. A sequential replay cannot satisfy this check.
func waitForWorkerWriters(ctx context.Context, gate *sql.Tx) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		var n int
		err := gate.QueryRowContext(ctx, `SELECT count(DISTINCT pid) FROM pg_locks
			WHERE locktype='advisory' AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid))`).Scan(&n)
		if err != nil || n == 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

func parallelWorkerWrites(t *testing.T, d database, first, second workerWrite) (json.RawMessage, int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	gate, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	calls := [2]workerWrite{first, second}
	for _, call := range calls {
		if _, err := gate.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "agent-worker/"+fixtureWorker+"/"+call.id); err != nil {
			t.Fatal(err)
		}
	}
	var results [2]struct {
		body   json.RawMessage
		notify int64
		err    error
	}
	for i, call := range calls {
		wg.Go(func() {
			r := &results[i]
			r.body, r.notify, r.err = d.write(ctx, fixtureWorker, call)
		})
	}
	if err := waitForWorkerWriters(ctx, gate); err != nil {
		t.Fatalf("%s: did not observe two concurrent writers: %v", first.operation, err)
	}
	if err := gate.Commit(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	var decoded [2]any
	for i, r := range results {
		if r.err != nil || json.Unmarshal(r.body, &decoded[i]) != nil {
			t.Fatalf("%s: write %d returned %s, %v", first.operation, i, r.body, r.err)
		}
	}
	a, b := results[0], results[1]
	if !reflect.DeepEqual(decoded[0], decoded[1]) || (a.notify == 0) == (b.notify == 0) {
		t.Fatalf("%s: expected equal responses and one notification, got %s (%d), %s (%d)", first.operation, a.body, a.notify, b.body, b.notify)
	}
	return a.body, max(a.notify, b.notify)
}

func replayCalls(t *testing.T) func(int, string, string) workerWrite {
	t.Helper()
	now := time.Now()
	return func(id int, operation, args string) workerWrite {
		t.Helper()
		if args != "" {
			args = "," + args
		}
		raw := fmt.Sprintf(`{"_request_id":"%08x-0000-4000-8000-%012x","_issued_at":%d,"session_id":1%s}`, now.Nanosecond(), id, now.Unix(), args)
		w, err := decodeWrite(strings.NewReader(raw), operation)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
}

func TestConcurrentWorkerReplay(t *testing.T) {
	d := workerReplayDatabase(t)
	ctx := t.Context()
	call := replayCalls(t)
	claim := call(1, "claim_session", `"max_active":1,"memory_mb":1024`)
	if _, _, err := d.write(ctx, fixtureWorker, claim); !errors.Is(err, errStaleWorker) {
		t.Fatal("unregistered worker", err)
	}
	if row, err := d.session(ctx, 1); err != nil || row.Status != "queued" || row.Owner != "" {
		t.Fatalf("rejected claim changed ownership: %+v %v", row, err)
	}
	var contact time.Time
	err := d.QueryRow("INSERT INTO agent_worker_registry(worker_id,last_contact,ready) VALUES ($1,now(),true) RETURNING last_contact", fixtureWorker).Scan(&contact)
	if err != nil {
		t.Fatal(err)
	}
	raw, notify := parallelWorkerWrites(t, d, claim, claim)
	var session map[string]any
	if notify != 1 || json.Unmarshal(raw, &session) != nil || session["worker_id"] != fixtureWorker || session["status"] != "starting" {
		t.Fatalf("unexpected assignment %s (%d)", raw, notify)
	}
	checkReplayOwnership(t, d, call(7, "claim_session", ""))
	for _, w := range []workerWrite{
		call(2, "transition_session", `"target":"running","started_at":"2026-01-02T03:04:05Z"`),
		call(3, "transition_session", `"target":"succeeded","exit_code":0,"finished_at":"2026-01-02T03:05:06Z"`),
	} {
		checkReplayTransition(t, d, w)
	}
	status := call(4, "add_event", `"kind":"status","payload":{"status":"succeeded"}`)
	if result, n := parallelWorkerWrites(t, d, status, status); string(result) != "null" || n != 1 {
		t.Fatal("event replay", string(result), n)
	}
	checkReplayEvents(t, d, contact)
	retry := func(id int) workerWrite { return call(id, "retry_session", `"note":"repeat"`) }
	raw, notify = parallelWorkerWrites(t, d, retry(5), retry(6))
	var successor int64
	err = d.QueryRow(`SELECT min(id) FROM agent_sessions WHERE id>1 AND trigger_ref='issue:1'
		HAVING count(*)=1 AND bool_and(status='queued' AND worker_id IS NULL)`).Scan(&successor)
	if err != nil || successor <= 1 || notify != successor || string(raw) != fmt.Sprint(successor) {
		t.Fatalf("retry returned %s (%d), unassigned successor %d: %v", raw, notify, successor, err)
	}
}

func checkReplayTransition(t *testing.T, d database, call workerWrite) {
	t.Helper()
	for range 2 {
		if result, _, err := d.write(t.Context(), fixtureWorker, call); err != nil || string(result) != "true" {
			t.Fatal("transition replay", string(result), err)
		}
	}
}

func checkReplayOwnership(t *testing.T, d database, another workerWrite) {
	t.Helper()
	ctx := t.Context()
	if r, n, err := d.write(ctx, fixtureWorker, another); err != nil || n != 0 || string(r) != "null" {
		t.Fatalf("session claimed twice: %s (%d) %v", r, n, err)
	}
	for worker, want := range map[string]int{fixtureWorker: 1, "other": 0} {
		raw, err := d.workerRead(ctx, worker, "sessions_in_status", map[string]any{"status": "starting"})
		var rows []struct{ ID int64 }
		if err != nil || json.Unmarshal(raw, &rows) != nil || rows == nil || len(rows) != want || (want == 1 && rows[0].ID != 1) {
			t.Fatalf("unexpected sessions for %s: %s %v", worker, raw, err)
		}
	}
}

func checkReplayEvents(t *testing.T, d database, contact time.Time) {
	t.Helper()
	events, err := d.events(t.Context(), 1, 0, 3)
	if err != nil || len(events) != 2 || events[0].Kind != "log" || events[1].Kind != "status" {
		t.Fatalf("unexpected assignment and status events: %v %v", events, err)
	}
	var assignment struct{ Lines []string }
	var status struct{ Status string }
	want := "Assigned to worker " + fixtureWorker + ". Last contact " + contact.UTC().Format("2006-01-02 15:04:05") + " UTC."
	if json.Unmarshal(events[0].Payload, &assignment) != nil || len(assignment.Lines) != 1 || assignment.Lines[0] != want ||
		json.Unmarshal(events[1].Payload, &status) != nil || status.Status != "succeeded" {
		t.Fatalf("unexpected event payloads: %s, %s", events[0].Payload, events[1].Payload)
	}
}
