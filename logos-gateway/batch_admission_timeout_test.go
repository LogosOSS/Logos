package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A rate-limited line needs a fresh admission check. A delayed checkpoint
// can block that check while the other line is already running.
func TestQueuePostgresAdmissionTimeoutPreservesRunningLine(t *testing.T) {
	g, first, _ := claimedTestQueue(t, "a,b")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	b, err := takeOverQueue(ctx, g, first)
	if err != nil || !b.resumed {
		t.Fatal("takeover", err)
	}
	lock, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	started := make(chan struct{})
	locked := make(chan struct{})
	run := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if batchText(parseObject(body)["input"]) == "b" {
			select {
			case <-started:
			case <-execution.Done():
				t.Error("first line did not start")
				return 500, nil, nil
			}
			if _, err := lock.ExecContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 FOR UPDATE", b.id); err != nil {
				t.Error(err)
				return 500, nil, nil
			}
			select {
			case <-locked:
				t.Error("dispatched before admission")
				return 500, nil, nil
			default:
				close(locked)
			}
			return 429, nil, http.Header{"Retry-After": {"0.01"}}
		}
		close(started)
		select {
		case <-locked:
		case <-execution.Done():
			t.Error("could not lock the next admission")
			return 500, nil, nil
		}
		select {
		case <-time.After(6 * time.Second):
		case <-execution.Done():
			t.Error("admission timeout interrupted a paid call", execution.Err())
		}
		if err := lock.Rollback(); err != nil {
			t.Error(err)
		}
		return 200, []byte(`{"usage":{"total_tokens":12}}`), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 2), run); !errors.Is(err, errQueueAdmissionTimeout) || ctx.Err() != nil {
		t.Fatal("expected only the second admission to time out", err)
	}
	var saved bool
	err = g.db.QueryRowContext(ctx, `SELECT runner_id=$2 AND lease_expires_at>now() AND status='in_progress'
 AND output_file_id IS NULL AND completed_requests=1 AND failed_requests=0
 AND (SELECT count(*)=1 AND bool_and(custom_id='a') FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, b.id, b.runner).Scan(&saved)
	if err != nil || !saved {
		t.Fatal("expected a valid lease and one saved response", err)
	}

	next, err := takeOverQueue(ctx, g, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 2), func(_ context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if batchText(parseObject(body)["input"]) != "b" {
			t.Error("replayed the paid line")
		}
		return 200, []byte("{}"), nil
	}); err != nil {
		t.Fatal(err)
	}
	requireQueueCompleted(t, g, next, 2)
}

func TestQueueAdmissionTimeoutRetainsWriteFailure(t *testing.T) {
	var failure queueWorkerFailure
	write := errors.New("checkpoint rejected")
	failure.record(errQueueAdmissionTimeout)
	failure.record(write)
	failure.record(sql.ErrNoRows)
	if !errors.Is(failure.err, errQueueAdmissionTimeout) || !errors.Is(failure.err, write) || errors.Is(failure.err, sql.ErrNoRows) {
		t.Fatalf("lost worker error or masked it as a transfer: %v", failure.err)
	}
}
