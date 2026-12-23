package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Reserve the same two lines used for recovery, optionally followed by
// additional lines that must not wait for the slowest earlier request.
func claimedTestQueue(t *testing.T, ids string) (*Gateway, queueLease, []queueLine) {
	t.Helper()
	g := &Gateway{db: queueTestDatabase(t)}
	var input strings.Builder
	for _, id := range strings.Split(ids, ",") {
		input.WriteString(`{"custom_id":"` + id + `","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"` + id + `"}}` + "\n")
	}
	lines, err := queueInput([]byte(input.String()), 0)
	if err != nil {
		t.Fatal(err)
	}
	id := insertTestQueue(t, g, input.String())
	b, err := g.claimQueue(t.Context(), 60)
	if err != nil || b.id != id {
		t.Fatalf("claim: %v", err)
	}
	return g, b, lines
}

func TestQueuePostgresSlowLineAllowsProgress(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a,b,c,d")
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	slow := make(chan struct{})
	third := make(chan struct{})
	run := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		switch batchText(parseObject(body)["input"]) {
		case "a":
			close(slow)
			select {
			case <-third:
			case <-execution.Done():
				t.Error("the third line never started while the first was running")
			}
		case "b":
			select {
			case <-slow:
			case <-execution.Done():
				t.Error("the first two lines did not run concurrently")
			}
		case "c":
			close(third)
		}
		return 200, []byte(`{"usage":{"total_tokens":1}}`), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 2), run); err != nil {
		t.Fatal(err)
	}
	var status string
	var completed, failed int
	var content []byte
	err := g.db.QueryRowContext(ctx, `SELECT b.status,b.completed_requests,b.failed_requests,c.content
 FROM batch_objects b JOIN batch_objects f ON f.upstream_id=b.output_file_id AND f.kind='file'
 JOIN batch_file_contents c ON c.batch_object_id=f.id WHERE b.id=$1`, b.id).Scan(&status, &completed, &failed, &content)
	if err != nil || status != "completed" || completed != 4 || failed != 0 {
		t.Fatalf("status=%s completed=%d failed=%d err=%v", status, completed, failed, err)
	}
	var ids []string
	for _, raw := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		ids = append(ids, batchText(parseObject([]byte(raw))["custom_id"]))
	}
	if strings.Join(ids, ",") != "a,b,c,d" {
		t.Fatalf("output order %v", ids)
	}
}

func TestQueuePostgresLostLeaseBeforePublishing(t *testing.T) {
	g, old, lines := claimedTestQueue(t, "a,b")
	ctx := t.Context()
	for _, line := range lines {
		row, failed := queueResult(line.customID, 200, []byte("{}"))
		if _, err := g.checkpointQueue(ctx, old, line.customID, row, failed, 60); err != nil {
			t.Fatal(err)
		}
	}
	// Transfer ownership after the final checkpoint and before publication.
	if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", old.id); err != nil {
		t.Fatal(err)
	}
	current, err := g.claimQueue(ctx, 60)
	if err != nil || current.id != old.id || current.runner == old.runner {
		t.Fatalf("reclaim: %v", err)
	}
	if err := g.finalizeQueue(ctx, old, lines, "completed"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("previous owner finalized the batch: %v", err)
	}
	var untouched bool
	err = g.db.QueryRowContext(ctx, `SELECT runner_id=$2 AND output_file_id IS NULL AND finished_at IS NULL AND settled_at IS NULL
 AND status='in_progress' AND completed_requests=2
 AND NOT EXISTS (SELECT FROM batch_objects WHERE kind='file' AND status='batch_output')
 FROM batch_objects WHERE id=$1`, old.id, current.runner).Scan(&untouched)
	if err != nil || !untouched {
		t.Fatalf("previous owner left a result file or changed the batch: %v", err)
	}
	if err := g.finalizeQueue(ctx, current, lines, "completed"); err != nil {
		t.Fatalf("new owner could not finish: %v", err)
	}
}

func TestQueuePostgresOnlyWorkerLosesLease(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a,b")
	ctx := t.Context()
	var calls int
	run := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		calls++
		if batchText(parseObject(body)["input"]) != "a" {
			t.Error("dispatched another line after lease loss")
		}
		// Simulate takeover before the only worker attempts to checkpoint.
		if _, err := g.db.ExecContext(execution, "UPDATE batch_objects SET runner_id=$2 WHERE id=$1", b.id, queueID("runner")); err != nil {
			t.Errorf("lease takeover failed: %v", err)
		}
		return 200, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 1), run); !errors.Is(err, sql.ErrNoRows) || calls != 1 {
		t.Fatalf("calls=%d, run error=%v", calls, err)
	}
	requireOnlyFirstLineSaved(t, g, b)
}

func requireOnlyFirstLineSaved(t *testing.T, g *Gateway, b queueLease) {
	t.Helper()
	ctx := t.Context()
	var preserved bool
	err := g.db.QueryRowContext(ctx, `SELECT output_file_id IS NULL AND finished_at IS NULL AND settled_at IS NULL
 AND status='in_progress' AND runner_id<>$2 AND completed_requests=0 AND failed_requests=0
 AND (SELECT count(*)=1 AND bool_and(custom_id='a' AND row->>'custom_id'='a') FROM batch_line_results WHERE batch_object_id=$1)
 AND NOT EXISTS (SELECT FROM batch_objects WHERE kind='file' AND status='batch_output')
 FROM batch_objects WHERE id=$1`, b.id, b.runner).Scan(&preserved)
	if err != nil || !preserved {
		t.Fatalf("expected only the completed line, without publishing progress or output: %v", err)
	}
}
