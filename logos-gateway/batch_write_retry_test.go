package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"testing"
)

// Sequence increments survive a transaction rollback. Count attempts for
// the same paid line separately from invocations of the inference service.
func TestQueueRetryCheckpointPostgres(t *testing.T) {
	for _, tc := range []struct {
		name, state      string
		reject, attempts int
		transfer         bool
	}{
		{"serialization failure", "40001", 1, 2, false},
		{"deadlock", "40P01", 2, 3, false},
		{"late insert", "40001", 1, 2, true},
		{"retries exhausted", "40P01", 3, 3, false},
		{"permanent error", "P0001", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, old, _ := claimedTestQueue(t, "a")
			ctx := t.Context()
			_, err := g.db.ExecContext(ctx, `CREATE SEQUENCE writes;
    CREATE FUNCTION fail_first_writes() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN
     IF nextval('writes') <= TG_ARGV[0]::int THEN
      RAISE EXCEPTION 'fixture rollback' USING ERRCODE=TG_ARGV[1];
     END IF;
     RETURN NEW;
    END $$;`)
			if err != nil {
				t.Fatal(err)
			}
			query := fmt.Sprintf("CREATE TRIGGER reject_write BEFORE INSERT ON batch_line_results FOR EACH ROW EXECUTE FUNCTION fail_first_writes('%d','%s')", tc.reject, tc.state)
			if _, err := g.db.ExecContext(ctx, query); err != nil {
				t.Fatal(err)
			}
			var next queueLease
			calls := 0
			dispatch := func(op context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
				calls++
				if tc.transfer && calls == 1 {
					var err error
					next, err = takeOverQueue(op, g, old)
					if err != nil {
						t.Error(err)
					}
				}
				return 200, []byte(`{"usage":{"total_tokens":13}}`), nil
			}
			err = g.runQueue(ctx, old, 60, make(chan struct{}, 1), dispatch)
			if tc.transfer {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("expected lease loss", err)
				}
				err = g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch)
			}
			var attempts int
			if e := g.db.QueryRowContext(ctx, "SELECT last_value FROM writes").Scan(&attempts); e != nil {
				t.Fatal(e)
			}
			if calls != 1 || attempts != tc.attempts {
				t.Fatalf("dispatches=%d, writes=%d, error=%v", calls, attempts, err)
			}
			if tc.reject == tc.attempts {
				var state interface{ SQLState() string }
				if !errors.As(err, &state) || state.SQLState() != tc.state {
					t.Fatal("expected original failure", err)
				}
				var waiting bool
				if e := g.db.QueryRowContext(ctx, `SELECT status='in_progress' AND runner_id=$2 AND output_file_id IS NULL
      AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
      FROM batch_objects WHERE id=$1`, old.id, old.runner).Scan(&waiting); e != nil || !waiting {
					t.Fatal("failure lost retry state", e)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			requireQueueCompleted(t, g, old, 1)
			var usage int
			if e := g.db.QueryRowContext(ctx, `SELECT row#>>'{response,body,usage,total_tokens}' FROM batch_line_results WHERE batch_object_id=$1`, old.id).Scan(&usage); e != nil || usage != 13 {
				t.Fatal("response changed during checkpoint retry", e)
			}
		})
	}
}
