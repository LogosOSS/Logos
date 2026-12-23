package main

import (
	"context"
	"net/http"
	"testing"
)

// Use a private test schema and one connection to simulate disagreement
// between the wall clocks without changing either system's time.
func TestQueuePostgresClockSkew(t *testing.T) {
	for _, tc := range []struct {
		name, skew, remaining, status string
		calls                         int
	}{
		{"database behind with time left", "-1 minute", "30 seconds", "completed", 1},
		{"database ahead with window closed", "1 minute", "-30 seconds", "expired", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			g, old, _ := claimedTestQueue(t, "a")
			g.db.SetMaxOpenConns(1)
			if _, err := g.db.ExecContext(ctx, `
SELECT set_config('search_path',quote_ident(current_schema())||',pg_catalog,public',false);
CREATE FUNCTION now() RETURNS timestamptz LANGUAGE sql STABLE AS $$
 SELECT pg_catalog.now()+current_setting('fixture.skew')::interval
$$;
CREATE FUNCTION clock_timestamp() RETURNS timestamptz LANGUAGE sql VOLATILE AS $$
 SELECT pg_catalog.clock_timestamp()+current_setting('fixture.skew')::interval
$$`); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.ExecContext(ctx, "SELECT set_config('fixture.skew',$1,false)", tc.skew); err != nil {
				t.Fatal(err)
			}
			if _, err := g.db.ExecContext(ctx, `UPDATE batch_objects SET created_at=now()-interval '24 hours'+$2::interval,lease_expires_at=now()-interval '1 second' WHERE id=$1`, old.id, tc.remaining); err != nil {
				t.Fatal(err)
			}
			b, err := g.claimQueue(ctx, 60)
			if err != nil || b.id != old.id {
				t.Fatal("resume under clock skew", err)
			}
			calls := 0
			run := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
				calls++
				return 200, []byte("{}"), nil
			}
			if err := g.runQueue(ctx, b, 60, make(chan struct{}, 1), run); err != nil {
				t.Fatal(err)
			}
			var status string
			var completed int
			err = g.db.QueryRowContext(ctx, "SELECT status,completed_requests FROM batch_objects WHERE id=$1", b.id).Scan(&status, &completed)
			if err != nil || calls != tc.calls || completed != tc.calls || status != tc.status {
				t.Fatalf("calls=%d completed=%d status=%q err=%v", calls, completed, status, err)
			}
		})
	}
}
