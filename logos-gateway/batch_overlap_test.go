package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/lib/pq"
)

func takeOverQueue(ctx context.Context, g *Gateway, old queueLease) (queueLease, error) {
	if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1", old.id); err != nil {
		return queueLease{}, err
	}
	return g.claimQueue(ctx, 60)
}

func TestQueuePostgresLateInsertFailure(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	var next queueLease
	run := func(operation context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
		var err error
		next, err = takeOverQueue(operation, g, old)
		if err != nil {
			t.Error(err)
			return 500, nil, nil
		}
		_, err = g.db.ExecContext(operation, `CREATE FUNCTION refuse_checkpoint() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'fixture refused checkpoint'; END $$;
 CREATE TRIGGER reject_checkpoint BEFORE INSERT ON batch_line_results
 FOR EACH ROW EXECUTE FUNCTION refuse_checkpoint()`)
		if err != nil {
			t.Error(err)
		}
		return 200, []byte("{}"), nil
	}
	err := g.runQueue(ctx, old, 60, make(chan struct{}, 1), run)
	var rejected *pq.Error
	if !errors.As(err, &rejected) || rejected.Code != "P0001" || rejected.Message != "fixture refused checkpoint" {
		t.Fatal("missing insert failure", err)
	}
	var resumable bool
	err = g.db.QueryRowContext(ctx, `SELECT runner_id=$2 AND output_file_id IS NULL AND finished_at IS NULL AND settled_at IS NULL
 AND status='in_progress' AND completed_requests=0 AND failed_requests=0
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, old.id, next.runner).Scan(&resumable)
	if err != nil || !resumable {
		t.Fatal("failed insert changed the new owner's state", err)
	}
	if _, err = g.db.ExecContext(ctx, "DROP TRIGGER reject_checkpoint ON batch_line_results"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	retry := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls++
		return 200, []byte("{}"), nil
	}
	if err = g.runQueue(ctx, next, 60, make(chan struct{}, 1), retry); err != nil || calls != 1 {
		t.Fatalf("resumed with %d attempts: %v", calls, err)
	}
	requireQueueCompleted(t, g, next, 1)
}

func requireQueueCompleted(t *testing.T, g *Gateway, b queueLease, count int) {
	t.Helper()
	var ok bool
	err := g.db.QueryRowContext(t.Context(), `SELECT status='completed' AND completed_requests=$2 AND failed_requests=0
 AND runner_id IS NULL AND output_file_id IS NOT NULL AND settled_at IS NOT NULL
 AND (SELECT count(*)=$2 FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, b.id, count).Scan(&ok)
	if err != nil || !ok {
		t.Fatalf("expected %d successful lines and one closed batch: %v", count, err)
	}
}

func TestQueuePostgresOverlappingOwners(t *testing.T) {
	for _, tc := range []struct {
		name, ids, late string
		status          int
		retry           bool
	}{
		{"previous result arrives while the same line is in flight", "a", "a", 500, false},
		{"previous result arrives before the next line starts", "a,b", "b", 200, false},
		{"previous result arrives before a rate limit retry", "a", "a", 200, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, old, lines := claimedTestQueue(t, tc.ids)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			started := make(chan struct{}, len(lines))
			release := make(chan struct{})
			done := make(chan error, 1)
			previous := func(execution context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
				started <- struct{}{}
				if batchText(parseObject(body)["input"]) != tc.late {
					<-execution.Done()
					return 500, nil, nil
				}

				select {
				case <-release:
					return tc.status, []byte(`{"owner":"previous"}`), nil
				case <-execution.Done():
					t.Error("previous owner was interrupted too early")
					return 500, nil, nil
				}
			}
			go func() { done <- g.runQueue(ctx, old, 60, make(chan struct{}, len(lines)), previous) }()
			// Every old dispatch must be in flight before the transfer.
			// A line still waiting for admission must stop on lease loss.
			for range lines {
				select {
				case <-started:
				case <-ctx.Done():
					t.Fatal("first owner did not start every line")
				}
			}
			next, err := takeOverQueue(ctx, g, old)
			if err != nil || next.id != old.id || next.runner == old.runner {
				t.Fatal("takeover", err)
			}
			calls := 0
			current := func(execution context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
				calls++
				if calls == 1 {
					// The new owner has already read its checkpoints when the old result arrives.
					close(release)
					select {
					case err := <-done:
						if !errors.Is(err, sql.ErrNoRows) {
							t.Error("expected loss of ownership", err)
						}
					case <-execution.Done():
						t.Error("old owner did not finish")
					}
					if tc.retry {
						return 429, nil, http.Header{"Retry-After": {"0.002"}}
					}
				}
				return 200, []byte(`{"owner":"current"}`), nil
			}
			if err = g.runQueue(ctx, next, 60, make(chan struct{}, 1), current); err != nil {
				t.Fatal(err)
			}
			if calls != 1 {
				t.Errorf("new owner dispatched %d times", calls)
			}
			var owner string
			err = g.db.QueryRowContext(ctx, `SELECT row#>>'{response,body,owner}' FROM batch_line_results WHERE batch_object_id=$1 AND custom_id='a'`, next.id).Scan(&owner)
			want := "current"
			if tc.retry {
				want = "previous"
			}
			if err != nil || owner != want {
				t.Errorf("saved owner %q, err=%v", owner, err)
			}
			requireQueueCompleted(t, g, next, len(lines))
		})
	}
}

// The previous runner has already saved a reply, but its transaction is
// still open when the replacement checks whether to dispatch the same line.
func TestQueuePostgresAdmissionDuringLateCheckpoint(t *testing.T) {
	for _, commit := range []bool{true, false} {
		name := "commit"
		if !commit {
			name = "rollback"
		}
		t.Run(name, func(t *testing.T) {
			g, old, _ := claimedTestQueue(t, "a")
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			next, err := takeOverQueue(ctx, g, old)
			if err != nil || !next.resumed || next.id != old.id {
				t.Fatal("takeover", err)
			}
			// Only the writer and the admission check can use this pool.
			g.db.SetMaxOpenConns(2)
			writer, err := g.db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Rollback()
			var pid int
			if err := g.db.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			_, err = writer.ExecContext(ctx, `WITH active AS (
 SELECT id FROM batch_objects WHERE id=$1 AND runner_id<>$2 FOR UPDATE
)
INSERT INTO batch_line_results(batch_object_id,custom_id,row,finished_at)
SELECT id,'a','{"id":"previous"}',now() FROM active`, old.id, old.runner)
			if err != nil {
				t.Fatal(err)
			}
			type result struct {
				cancelled, finished bool
				err                 error
			}
			done := make(chan result, 1)
			go func() {
				cancelled, finished, err := g.queueLineState(ctx, next, "a")
				done <- result{cancelled, finished, err}
			}()
			// Release the writer only once this specific reader is waiting.
			for {
				select {
				case early := <-done:
					t.Fatalf("admission returned before the checkpoint completed: %+v", early)
				default:
				}
				var waiting bool
				if err := writer.QueryRowContext(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting {
					break
				}
			}
			if commit {
				err = writer.Commit()
			} else {
				err = writer.Rollback()
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case got := <-done:
				if got.err != nil || got.cancelled || got.finished != commit {
					t.Fatalf("expected finished=%t after %s, got %+v", commit, name, got)
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

func TestQueuePostgresFirstOwnerUnaffected(t *testing.T) {
	g, first, _ := claimedTestQueue(t, "a")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 FOR UPDATE", first.id); err != nil {
		t.Fatal(err)
	}
	cancelled, finished, err := g.queueLineState(ctx, first, "a")
	if err != nil || cancelled || finished {
		t.Fatal("first owner was blocked by a row lock", err)
	}
}

func TestQueuePostgresResumedAdmissionBounded(t *testing.T) {
	g, first, _ := claimedTestQueue(t, "a")
	ctx, cancel := context.WithTimeout(t.Context(), 9*time.Second)
	defer cancel()
	next, err := takeOverQueue(ctx, g, first)
	if err != nil || !next.resumed {
		t.Fatal("takeover", err)
	}
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 FOR UPDATE", first.id); err != nil {
		t.Fatal(err)
	}
	cancelled, finished, err := g.queueLineState(ctx, next, "a")
	if err == nil || cancelled || finished || ctx.Err() != nil {
		t.Fatal("resumed admission is unbounded or bypassed lock", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	cancelled, finished, err = g.queueLineState(ctx, next, "a")
	if err != nil || cancelled || finished {
		t.Fatal("admission after release", err)
	}
	if _, err := g.db.ExecContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 FOR UPDATE NOWAIT", first.id); err != nil {
		t.Fatal("admission retained its row lock", err)
	}
}
