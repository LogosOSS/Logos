package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A short rate-limit delay can finish before the next heartbeat. A runner
// that lost the batch in the meantime must not send another paid request.
func TestQueueRetryChecksCurrentOwnerPostgres(t *testing.T) {
	for _, mode := range []string{"cancelled", "transferred", "expired"} {
		t.Run(mode, func(t *testing.T) {
			g, b, _ := claimedTestQueue(t, "a")
			ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
			defer stop()
			calls := 0
			var next queueLease
			run := func(op context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
				calls++
				if calls > 1 {
					return 200, []byte("{}"), nil
				}
				var err error
				switch mode {
				case "cancelled":
					_, err = g.db.ExecContext(op, "UPDATE batch_objects SET status='cancelling',cancel_requested=true WHERE id=$1", b.id)
				case "transferred":
					next, err = takeOverQueue(op, g, b)
				case "expired":
					_, err = g.db.ExecContext(op, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", b.id)
				}
				if err != nil {
					t.Error(err)
				}
				return http.StatusTooManyRequests, nil, http.Header{"Retry-After": {"0.002"}}
			}
			slots := make(chan struct{}, 1)
			err := g.runQueue(ctx, b, 60, slots, run)
			if calls != 1 || len(slots) != 0 {
				t.Fatalf("attempts=%d, held slots=%d, error=%v", calls, len(slots), err)
			}
			if mode == "cancelled" {
				var cancelled bool
				if err != nil {
					t.Fatal(err)
				}
				err = g.db.QueryRowContext(ctx, `SELECT status='cancelled' AND completed_requests=0 AND failed_requests=0
     AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
     FROM batch_objects WHERE id=$1`, b.id).Scan(&cancelled)
				if err != nil || !cancelled {
					t.Fatalf("cancellation lost: %v", err)
				}
				return
			}
			if !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("expected lease loss, got %v", err)
			}
			if mode == "expired" {
				next, err = g.claimQueue(ctx, 60)
				if err != nil {
					t.Fatal(err)
				}
			}
			if next.id != b.id || next.runner == b.runner {
				t.Fatal("missing replacement owner")
			}
			if err := g.runQueue(ctx, next, 60, slots, run); err != nil || calls != 2 {
				t.Fatalf("replacement owner: attempts=%d, err=%v", calls, err)
			}
			requireQueueCompleted(t, g, next, 1)
		})
	}
}

// Occupy the only shared slot until the first runner has renewed its lease.
// Transfer the batch and finish it before that runner can dispatch.
func TestQueueTakeoverWhileWaitingForSlotPostgres(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a")
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	done := make(chan error, 1)
	stale := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		t.Error("superseded runner dispatched a completed line")
		return 200, []byte("{}"), nil
	}
	go func() { done <- g.runQueue(ctx, b, 120, slots, stale) }()
	for {
		var renewed bool
		if err := g.db.QueryRowContext(ctx, "SELECT lease_expires_at>now()+interval '100 seconds' FROM batch_objects WHERE id=$1", b.id).Scan(&renewed); err != nil {
			t.Fatal(err)
		}
		if renewed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	next, err := takeOverQueue(ctx, g, b)
	if err != nil || next.id != b.id || next.runner == b.runner {
		t.Fatal("takeover", err)
	}
	calls := 0
	run := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return 200, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), run); err != nil || calls != 1 {
		t.Fatalf("new owner dispatched %d times: %v", calls, err)
	}
	<-slots
	if err := waitForQueueStop(t, ctx, done); !errors.Is(err, sql.ErrNoRows) || len(slots) != 0 {
		t.Fatalf("previous owner held %d slots: %v", len(slots), err)
	}
	requireQueueCompleted(t, g, next, 1)
}
