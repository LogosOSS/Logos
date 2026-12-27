package main

import (
	"fmt"
	"testing"
)

type completionCase struct{ from, to, extra, status string }

func TestCancellationWinsOverStaleWorkerTransitions(t *testing.T) {
	d := workerReplayDatabase(t)
	ctx := t.Context()
	if _, err := d.Exec(`UPDATE agent_sessions SET status='running',worker_id=$1,trigger_kind='analysis',
		error='cancel_requested: repository link removed or retargeted' WHERE id=1`, fixtureWorker); err != nil {
		t.Fatal(err)
	}
	call := replayCalls(t)
	for i, target := range []string{"paused", "finalizing", "succeeded", "failed"} {
		transition := call(i+1, "transition_session", fmt.Sprintf(`"target":"%s","expected_status":"running"`, target))
		if result, ring, err := d.write(ctx, fixtureWorker, transition); err != nil || string(result) != "false" || ring != 0 {
			t.Fatal(target, string(result), ring, err)
		}
	}
	cancel := call(5, "transition_session", `"target":"cancelled","expected_status":"running"`)
	if result, ring, err := d.write(ctx, fixtureWorker, cancel); err != nil || string(result) != "true" || ring != 1 {
		t.Fatal(string(result), ring, err)
	}
}

func TestTerminalEventsCommitWithSession(t *testing.T) {
	for _, tc := range []completionCase{
		{"finalizing", "succeeded", `,"exit_code":0,"pr_url":"https://example.invalid/review/1"`, `{"status":"succeeded","exit_code":0,"error":null}`},
		{"running", "failed", `,"error":"test","exit_code":7`, `{"status":"failed","error":"test","exit_code":7}`},
		{"starting", "cancelled", "", `{"status":"cancelled"}`},
		{"finalizing", "cancelled", `,"error":"closed"`, `{"status":"cancelled","reason":"closed"}`},
		{"paused", "cancelled", "", `{"status":"cancelled"}`},
	} {
		t.Run(tc.from+" to "+tc.to, func(t *testing.T) {
			d := workerReplayDatabase(t)
			ctx := t.Context()
			if _, err := d.Exec("UPDATE agent_sessions SET status=$1,worker_id=$2 WHERE id=1", tc.from, fixtureWorker); err != nil {
				t.Fatal(err)
			}
			call := replayCalls(t)
			transition := call(1, "transition_session", fmt.Sprintf(`"target":"%s","expected_status":"%s"%s`, tc.to, tc.from, tc.extra))
			verifyCompletionRollback(t, d, transition, tc.from)
			for _, want := range []int64{1, 0} {
				raw, signal, err := d.write(ctx, fixtureWorker, transition)
				if err != nil || string(raw) != "true" || signal != want {
					t.Fatal(string(raw), signal, err)
				}
			}
			tc.checkEvents(t, d)
			follow := call(2, "add_event", `"kind":"status","payload":`+tc.status)
			for range 2 {
				if _, _, err := d.write(ctx, fixtureWorker, follow); err != nil {
					t.Fatal(err)
				}
			}
			tc.checkEvents(t, d)
			if tc.to == "succeeded" {
				link := call(3, "add_event", `"kind":"pull_request","payload":{"url":"https://example.invalid/review/1"}`)
				reply := call(4, "add_event", `"kind":"pull_request","payload":{"url":"https://example.invalid/review/1","reply":true}`)
				for _, w := range []workerWrite{link, reply} {
					if _, _, err := d.write(ctx, fixtureWorker, w); err != nil {
						t.Fatal(err)
					}
				}
				var replies int
				if err := d.QueryRow(`SELECT count(*) FROM agent_events WHERE session_id=1 AND kind='pull_request' AND payload->>'reply'='true'`).Scan(&replies); err != nil || replies != 1 {
					t.Fatal("missing separate review reply", replies, err)
				}
				tc.checkEvents(t, d)
			}
			// A worker can report an event missing after a transition on an older API.
			if _, err := d.Exec("DELETE FROM agent_events WHERE session_id=1 AND kind='status'"); err != nil {
				t.Fatal(err)
			}
			legacy := call(5, "add_event", `"kind":"status","payload":`+tc.status)
			if _, _, err := d.write(ctx, fixtureWorker, legacy); err != nil {
				t.Fatal(err)
			}
			tc.checkEvents(t, d)
		})
	}
}

func verifyCompletionRollback(t *testing.T, d database, transition workerWrite, from string) {
	t.Helper()
	if _, err := d.Exec("ALTER TABLE agent_events ADD CONSTRAINT reject_status CHECK(kind!='status') NOT VALID"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.write(t.Context(), fixtureWorker, transition); err == nil {
		t.Fatal("commit despite failed status insert")
	}
	var before string
	var receipts, events int
	err := d.QueryRow(`SELECT status,(SELECT count(*) FROM agent_worker_receipts WHERE request_id=$1),
        (SELECT count(*) FROM agent_events WHERE session_id=1) FROM agent_sessions WHERE id=1`, transition.id).Scan(&before, &receipts, &events)
	if err != nil || before != from || receipts != 0 || events != 0 {
		t.Fatal("partial mutation", before, receipts, events, err)
	}
	if _, err := d.Exec("ALTER TABLE agent_events DROP CONSTRAINT reject_status"); err != nil {
		t.Fatal(err)
	}
}

func (tc completionCase) checkEvents(t *testing.T, d database) {
	t.Helper()
	wantLinks, wantCapacity := 0, 0
	if tc.to == "succeeded" {
		wantLinks = 1
	}
	if tc.from == "paused" {
		wantCapacity = 1
	}
	var links, status, matched, capacity int
	err := d.QueryRow(`SELECT count(*) FILTER(WHERE kind='pull_request' AND payload='{"url":"https://example.invalid/review/1"}'::jsonb),
       count(*) FILTER(WHERE kind='status'),count(*) FILTER(WHERE kind='status' AND payload=$1::jsonb),
       count(*) FILTER(WHERE kind='capacity') FROM agent_events WHERE session_id=1`, tc.status).Scan(&links, &status, &matched, &capacity)
	if err != nil || links != wantLinks || status != 1 || matched != 1 || capacity != wantCapacity {
		t.Fatalf("published links %d, status %d, matching %d, capacity %d, error %v", links, status, matched, capacity, err)
	}
}
