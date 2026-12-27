package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
)

func TestQueuePostgresLeaseLostBeforeStart(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", old.id); err != nil {
		t.Fatal(err)
	}
	current, err := g.claimQueue(ctx, 60)
	if err != nil || current.id != old.id || current.runner == old.runner {
		t.Fatal("failed to transfer queued batch", err)
	}
	calls := 0
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return 200, []byte("{}"), nil
	}
	err = g.runQueue(ctx, old, 60, make(chan struct{}, 1), dispatch)
	if calls != 0 || !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("superseded runner dispatched %d times before returning %v", calls, err)
	}
	if err := g.runQueue(ctx, current, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Errorf("one line caused %d dispatches across two owners", calls)
	}
}

func TestQueuePostgresCancelledBeforeStart(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET cancel_requested=true,status='cancelling' WHERE id=$1", b.id); err != nil {
		t.Fatal(err)
	}
	calls := 0
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return 200, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	var closed bool
	err := g.db.QueryRowContext(ctx, `SELECT status='cancelled' AND completed_requests=0 AND failed_requests=0
 AND finished_at IS NOT NULL AND settled_at IS NOT NULL AND runner_id IS NULL
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, b.id).Scan(&closed)
	if err != nil || !closed || calls != 0 {
		t.Errorf("cancel before first line: dispatches=%d closed=%t err=%v", calls, closed, err)
	}
}

func TestQueuePostgresLeaseCheckFailsBeforeStart(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	if err := refuseQueueRenewals(ctx, g); err != nil {
		t.Fatal(err)
	}
	calls := 0
	err := g.runQueue(ctx, b, 60, make(chan struct{}, 1), func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return 200, []byte("{}"), nil
	})
	if err == nil || calls != 0 {
		t.Fatalf("renewal failure admitted work: calls=%d err=%v", calls, err)
	}
	var resumable bool
	if err := g.db.QueryRowContext(ctx, `SELECT runner_id=$2 AND finished_at IS NULL AND settled_at IS NULL
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, b.id, b.runner).Scan(&resumable); err != nil || !resumable {
		t.Fatalf("failed renewal changed batch state: %v", err)
	}
}

func refuseQueueRenewals(ctx context.Context, g *Gateway) error {
	_, err := g.db.ExecContext(ctx, `CREATE FUNCTION refuse_renewal() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'fixture renewal refused'; END $$;
 CREATE TRIGGER reject_lease_update BEFORE UPDATE OF lease_expires_at ON batch_objects
 FOR EACH ROW EXECUTE FUNCTION refuse_renewal()`)
	return err
}
