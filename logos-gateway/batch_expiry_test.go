package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A rate-limit retry can observe an expired lease before its next heartbeat.
// The same runner still owns a different line with a measured response.
func TestQueueRetryExpiryKeepsRunningReplyPostgres(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a,b")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, expired := make(chan struct{}), make(chan struct{})
	run := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if batchText(parseObject(body)["input"]) == "a" {
			close(started)
			select {
			case <-expired:
			case <-ctx.Done():
				t.Error("second line did not reach rate limit")
				return 500, nil, nil
			}
			// Wait for the retry to observe expiry and protect the pending
			// reply. Do not wait for the ordinary heartbeat.
			for {
				var protected bool
				err := g.db.QueryRowContext(execution, `SELECT runner_id=$2 AND lease_expires_at>clock_timestamp()
 FROM batch_objects WHERE id=$1`, b.id, b.runner).Scan(&protected)
				if err != nil {
					t.Error("interrupted a measured response before its checkpoint", err)
					return 500, nil, nil
				}
				if protected {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if _, err := g.claimQueue(execution, 60); !errors.Is(err, sql.ErrNoRows) {
				t.Errorf("another runner could replay a pending reply: %v", err)
			}
			return 200, []byte(`{"usage":{"total_tokens":12}}`), nil
		}
		select {
		case <-started:
		case <-ctx.Done():
			t.Error("first line did not start")
			return 500, nil, nil
		}
		select {
		case <-expired:
			t.Error("retried with expired lease")
			return 500, nil, nil
		default:
		}
		if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", b.id); err != nil {
			t.Error(err)
		}
		close(expired)
		return 429, nil, http.Header{"Retry-After": {"0.005"}}
	}
	slots := make(chan struct{}, 2)
	if err := g.runQueue(ctx, b, 60, slots, run); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected expired lease, got %v", err)
	}
	next, err := g.claimQueue(ctx, 60)
	if err != nil || next.id != b.id || next.runner == b.runner {
		t.Fatal("late checkpoint must not strand the lease", err)
	}
	if err := g.runQueue(ctx, next, 60, slots, func(_ context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
		if batchText(parseObject(body)["input"]) != "b" {
			t.Error("replayed a measured request")
		}
		return 200, []byte("{}"), nil
	}); err != nil {
		t.Fatal(err)
	}
	requireQueueCompleted(t, g, next, 2)
}

func TestQueueFirstAdmissionBoundsTableLockPostgres(t *testing.T) {
	g, first, _ := claimedTestQueue(t, "a")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "LOCK TABLE batch_objects IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	cancelled, finished, err := g.queueLineState(ctx, first, "a")
	if !errors.Is(err, errQueueAdmissionTimeout) || ctx.Err() != nil || cancelled || finished {
		t.Fatalf("expected a bounded wait before first dispatch, got %v", err)
	}
}
