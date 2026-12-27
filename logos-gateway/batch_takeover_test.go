package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueuePostgresCompletedLineSurvivesTransfer(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a,b")
	ctx := t.Context()
	var next queueLease
	calls := map[string]int{}
	dispatch := func(operation context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		id := batchText(parseObject(body)["input"])
		calls[id]++
		if id == "a" && calls[id] == 1 {
			if _, err := g.db.ExecContext(operation, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", old.id); err != nil {
				t.Error(err)
				return 500, nil, nil
			}
			var err error
			next, err = g.claimQueue(operation, 60)
			if err != nil {
				t.Error(err)
				return 500, nil, nil
			}
		}
		return 200, []byte(`{"usage":{"total_tokens":1}}`), nil
	}
	if err := g.runQueue(ctx, old, 60, make(chan struct{}, 1), dispatch); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("transfer failure %v", err)
	}
	if next.id != old.id || next.runner == old.runner || calls["a"] != 1 || calls["b"] != 0 {
		t.Fatal("transfer or interruption failed")
	}
	var saved bool
	err := g.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM batch_line_results WHERE batch_object_id=$1 AND custom_id='a')`, old.id).Scan(&saved)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	if !saved || calls["a"] != 1 || calls["b"] != 1 {
		t.Errorf("first line saved=%t, dispatches: a=%d b=%d", saved, calls["a"], calls["b"])
	}
}

// The result of a finished request can outlive its lease. The runner must
// never overwrite the new owner's row or add output to a closed batch.
func TestQueuePostgresPreservesNewOwnerResult(t *testing.T) {
	for _, closed := range []bool{false, true} {
		name := "existing result"
		if closed {
			name = "closed batch"
		}
		t.Run(name, func(t *testing.T) {
			g, old, _ := claimedTestQueue(t, "a")
			run := func(ctx context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
				_, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET runner_id=$2 WHERE id=$1", old.id, queueID("runner"))
				if err != nil {
					t.Error(err)
					return 500, nil, nil
				}
				if closed {
					_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET status='completed',finished_at=now(),settled_at=now(),runner_id=NULL WHERE id=$1", old.id)
				} else {
					_, err = g.db.ExecContext(ctx, `INSERT INTO batch_line_results(batch_object_id,custom_id,row,finished_at) VALUES($1,'a','{"id":"current"}',now())`, old.id)
				}
				if err != nil {
					t.Error(err)
				}
				return 200, []byte("{}"), nil
			}
			if err := g.runQueue(t.Context(), old, 60, make(chan struct{}, 1), run); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("expected loss of ownership", err)
			}
			var rows, current int
			err := g.db.QueryRowContext(t.Context(), `SELECT count(*),count(*) FILTER(WHERE row->>'id'='current') FROM batch_line_results WHERE batch_object_id=$1`, old.id).Scan(&rows, &current)
			if err != nil || rows != current || (closed && rows != 0) || (!closed && rows != 1) {
				t.Fatalf("rows=%d current=%d err=%v", rows, current, err)
			}
		})
	}
}

func TestQueuePostgresConcurrentTransfer(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a,b")
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	otherStarted := make(chan struct{})
	run := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if batchText(parseObject(body)["input"]) == "b" {
			close(otherStarted)
			<-execution.Done()
			if !errors.Is(execution.Err(), context.Canceled) {
				t.Error("other line did not stop on transfer")
			}
			return 200, []byte("{}"), nil
		}
		select {
		case <-otherStarted:
		case <-execution.Done():
			t.Error("other line did not start")
			return 500, nil, nil
		}
		if _, err := g.db.ExecContext(execution, "UPDATE batch_objects SET runner_id=$2 WHERE id=$1", b.id, queueID("runner")); err != nil {
			t.Error(err)
		}
		return 200, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 2), run); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("expected loss of ownership", err)
	}
	requireOnlyFirstLineSaved(t, g, b)
}

func TestQueuePostgresInterruptedHeartbeat(t *testing.T) {
	for _, reason := range []string{"transfer", "database failure"} {
		t.Run(reason, func(t *testing.T) {
			g, b, _ := claimedTestQueue(t, "a,b")
			parent, stop := context.WithTimeout(t.Context(), 8*time.Second)
			defer stop()
			var started atomic.Int32
			run := func(execution context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
				// Break the next renewal only after both requests are in flight.
				if started.Add(1) == 2 {
					if reason == "transfer" {
						if _, err := g.db.ExecContext(execution, "UPDATE batch_objects SET runner_id=$2 WHERE id=$1", b.id, queueID("runner")); err != nil {
							t.Error(err)
						}
					} else {
						if err := refuseQueueRenewals(execution, g); err != nil {
							t.Error(err)
						}
					}
				}
				<-execution.Done()
				if !errors.Is(execution.Err(), context.Canceled) || parent.Err() != nil {
					t.Error("heartbeat did not cancel both requests")
				}
				return 200, []byte("{}"), nil
			}
			err := g.runQueue(parent, b, 1, make(chan struct{}, 2), run)
			if !errors.Is(err, context.Canceled) || parent.Err() != nil || started.Load() != 2 {
				t.Fatalf("requests=%d parent=%v run=%v", started.Load(), parent.Err(), err)
			}
			var untouched bool
			err = g.db.QueryRowContext(parent, `SELECT output_file_id IS NULL AND finished_at IS NULL AND settled_at IS NULL
 AND status='in_progress' AND completed_requests=0 AND failed_requests=0
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 AND NOT EXISTS (SELECT FROM batch_objects WHERE kind='file' AND status='batch_output')
 FROM batch_objects WHERE id=$1`, b.id).Scan(&untouched)
			if err != nil || !untouched {
				t.Fatalf("interrupted batch published results: %v", err)
			}
		})
	}
}
