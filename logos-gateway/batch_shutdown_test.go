package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestQueuePostgresShutdownDuringLeaseLoss(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a")
	deadline, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	parent, shutdown := context.WithCancelCause(deadline)
	defer shutdown(nil)
	shutdownCause := errors.New("fixture shutdown")
	run := func(execution context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
		// The heartbeat must observe the transfer and stop the running line.
		if _, err := g.db.ExecContext(execution, "UPDATE batch_objects SET runner_id=$2 WHERE id=$1", b.id, queueID("runner")); err != nil {
			t.Errorf("lease takeover failed: %v", err)
			return 500, nil, nil
		}
		<-execution.Done()
		if !errors.Is(execution.Err(), context.Canceled) || parent.Err() != nil {
			t.Error("lease loss did not interrupt the in-flight line")
		}
		shutdown(shutdownCause)
		return 200, []byte("{}"), nil
	}
	err := g.runQueue(parent, b, 1, make(chan struct{}, 1), run)
	if !errors.Is(err, context.Canceled) || !errors.Is(context.Cause(parent), shutdownCause) {
		t.Fatalf("shutdown was lost: %v", err)
	}
	var untouched bool
	err = g.db.QueryRowContext(t.Context(), `SELECT output_file_id IS NULL AND finished_at IS NULL AND settled_at IS NULL
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 AND NOT EXISTS (SELECT FROM batch_objects WHERE kind='file' AND status='batch_output')
 FROM batch_objects WHERE id=$1`, b.id).Scan(&untouched)
	if err != nil || !untouched {
		t.Fatalf("cancelled owner wrote results: %v", err)
	}
}
