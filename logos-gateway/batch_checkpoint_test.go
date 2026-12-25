package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lib/pq"
)

// Both calls finish after the transfer. Keep the only database connection
// occupied until both replies are waiting for it, in either order.
func blockCompletedPair(t *testing.T, ctx context.Context, g *Gateway, old queueLease) (queueLease, *sql.Conn, <-chan error) {
	t.Helper()
	g.db.SetMaxOpenConns(1)
	started := make(chan struct{}, 2)
	finish := make(chan struct{})
	dispatch := func(op context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
		started <- struct{}{}
		select {
		case <-finish:
		case <-op.Done():
			t.Error("call interrupted before the reply")
		}
		return http.StatusOK, []byte(`{"charged":true}`), nil
	}
	done := make(chan error, 1)
	go func() { done <- g.runQueue(ctx, old, 60, make(chan struct{}, 2), dispatch) }()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("both calls must start before takeover")
		}
	}
	next, err := takeOverQueue(ctx, g, old)
	if err != nil || next.id != old.id || next.runner == old.runner {
		t.Fatal("takeover", err)
	}
	conn, err := g.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	target := g.db.Stats().WaitCount + 2
	close(finish)
	for g.db.Stats().WaitCount < target {
		if ctx.Err() != nil {
			t.Fatal("both checkpoints must be waiting for a connection")
		}
		time.Sleep(time.Millisecond)
	}
	return next, conn, done
}

func waitForQueueStop(t *testing.T, ctx context.Context, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		t.Fatal("previous owner did not stop")
		return nil
	}
}

func TestQueueCompletedSiblingsOnTakeoverPostgres(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a,b")
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	next, conn, done := blockCompletedPair(t, ctx, g, old)
	conn.Close()
	if err := waitForQueueStop(t, ctx, done); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected ownership change, got %v", err)
	}
	var kept bool
	err := g.db.QueryRowContext(ctx, `SELECT runner_id=$2 AND finished_at IS NULL AND output_file_id IS NULL
 AND completed_requests=0 AND failed_requests=0 AND
 (SELECT count(*)=2 AND bool_and((row#>>'{response,body,charged}') IS NOT DISTINCT FROM 'true')
 FROM batch_line_results WHERE batch_object_id=$1) FROM batch_objects WHERE id=$1`, old.id, next.runner).Scan(&kept)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	retry := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return http.StatusOK, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), retry); err != nil || !kept || calls != 0 {
		t.Fatalf("both results preserved=%t, repeated calls=%d, err=%v", kept, calls, err)
	}
	requireQueueCompleted(t, g, next, 2)
}

func TestQueueSecondCheckpointFailurePostgres(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a,b")
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	_, err := g.db.ExecContext(ctx, `CREATE FUNCTION refuse_second() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF EXISTS(SELECT FROM batch_line_results WHERE batch_object_id=NEW.batch_object_id) THEN
   RAISE EXCEPTION 'second checkpoint refused';
  END IF;
  RETURN NEW;
 END $$;
 CREATE TRIGGER reject_second BEFORE INSERT ON batch_line_results
 FOR EACH ROW EXECUTE FUNCTION refuse_second()`)
	if err != nil {
		t.Fatal(err)
	}
	_, conn, done := blockCompletedPair(t, ctx, g, old)
	conn.Close()
	err = waitForQueueStop(t, ctx, done)
	var pg *pq.Error
	if !errors.As(err, &pg) || pg.Code != "P0001" || pg.Message != "second checkpoint refused" {
		t.Fatalf("storage error hidden by lease transfer: %v", err)
	}
}

func TestQueueShutdownAbortsWaitingCheckpointsPostgres(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a,b")
	deadline, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	parent, shutdown := context.WithCancel(deadline)
	defer shutdown()
	_, conn, done := blockCompletedPair(t, parent, g, old)
	shutdown()
	if err := waitForQueueStop(t, deadline, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown: %v", err)
	}
	conn.Close()
	var untouched bool
	err := g.db.QueryRowContext(deadline, `SELECT finished_at IS NULL AND output_file_id IS NULL
 AND NOT EXISTS(SELECT FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, old.id).Scan(&untouched)
	if err != nil || !untouched {
		t.Fatalf("checkpoint after shutdown: %v", err)
	}
}

// The grace period is measured from loss of ownership, not from dispatch.
func TestQueueCheckpointDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		execution, lost := context.WithCancel(t.Context())
		defer lost()
		checkpoints, finish := queueCheckpointContext(t.Context(), execution)
		defer finish()
		time.Sleep(time.Hour)
		lost()
		synctest.Wait()
		time.Sleep(30*time.Second - time.Nanosecond)
		if err := checkpoints.Err(); err != nil {
			t.Fatalf("interrupted a finished reply early: %v", err)
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if !errors.Is(checkpoints.Err(), context.Canceled) {
			t.Fatal("blocked checkpoint outlived the grace period")
		}
	})
}

func TestQueueCheckpointShutdownDuringDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, shutdown := context.WithCancel(t.Context())
		defer shutdown()
		execution, lost := context.WithCancel(parent)
		defer lost()
		checkpoints, finish := queueCheckpointContext(parent, execution)
		defer finish()
		lost()
		synctest.Wait()
		shutdown()
		if !errors.Is(checkpoints.Err(), context.Canceled) {
			t.Fatal("shutdown must stop writes immediately")
		}
	})
}
