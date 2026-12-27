package main

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"testing"
)

// Reclaiming a partially paid batch must not erase its progress when
// the original input or its authorizing key has disappeared.
func TestQueueFailedResumeRetainsProgressPostgres(t *testing.T) {
	for _, failure := range []string{"deleted key", "missing file", "disabled key"} {
		t.Run(failure, func(t *testing.T) {
			g, old, _ := claimedTestQueue(t, "z,a,b,pending")
			ctx := t.Context()
			for _, line := range []struct {
				id     string
				status int
			}{{"z", 200}, {"a", 403}} {
				row, failed := queueResult(line.id, line.status, []byte("{}"))
				if _, err := g.checkpointQueue(ctx, old, line.id, row, failed, 60); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch failure {
			case "deleted key":
				_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET api_key_id=NULL WHERE id=$1", old.id)
			case "missing file":
				_, err = g.db.ExecContext(ctx, "DELETE FROM batch_file_contents")
			case "disabled key":
				// Shadow the key in this test's schema, leaving the shared fixture intact.
				_, err = g.db.ExecContext(ctx, "CREATE TABLE api_keys AS SELECT id,false AS is_active,internal_service FROM public.api_keys WHERE id=501")
			}
			if err != nil {
				t.Fatal(err)
			}
			next, err := takeOverQueue(ctx, g, old)
			if err != nil || next.id != old.id || !next.resumed {
				t.Fatal("takeover", err)
			}
			// The former owner recorded a response after the handoff. Its write
			// cannot update counters belonging to a different owner.
			row, failed := queueResult("b", 200, []byte("{}"))
			if _, err := g.checkpointDispatchedLine(ctx, old, "b", row, failed, 60); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("expected lease loss", err)
			}
			calls := 0
			dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
				calls++
				return 200, []byte("{}"), nil
			}
			if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch); err != nil {
				t.Fatal(err)
			}
			var closed bool
			var good, bad int
			err = g.db.QueryRowContext(ctx, `SELECT completed_requests,failed_requests,
    status='failed' AND settled_at IS NOT NULL AND finished_at IS NOT NULL
    AND runner_id IS NULL AND lease_expires_at IS NULL AND output_file_id IS NULL
    AND (SELECT count(*) FROM batch_line_results WHERE batch_object_id=$1)=3
    AND NOT EXISTS(SELECT FROM batch_objects WHERE kind='file' AND status='batch_output')
    FROM batch_objects WHERE id=$1`, old.id).Scan(&good, &bad, &closed)
			if err != nil || calls != 0 || !closed || good != 2 || bad != 1 {
				t.Fatalf("completed=%d failed=%d closed=%v dispatches=%d err=%v", good, bad, closed, calls, err)
			}
		})
	}
}

func TestQueueAcceptedBeforeLimitChangePostgres(t *testing.T) {
	for _, tc := range []string{"resumed", "cancelled", "no total", "wrong total"} {
		t.Run(tc, func(t *testing.T) {
			g, old, _ := claimedTestQueue(t, "z,a,pending")
			ctx := t.Context()
			for _, id := range []string{"a", "z"} {
				row, failed := queueResult(id, 200, []byte("{}"))
				if _, err := g.checkpointQueue(ctx, old, id, row, failed, 60); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			switch tc {
			case "cancelled":
				_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET status='cancelling',cancel_requested=true WHERE id=$1", old.id)
			case "no total":
				_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET total_requests=0 WHERE id=$1", old.id)
			case "wrong total":
				_, err = g.db.ExecContext(ctx, "UPDATE batch_objects SET total_requests=2 WHERE id=$1", old.id)
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("LOGOS_MAX_BATCH_REQUESTS", "1")
			var content []byte
			if err = g.db.QueryRowContext(ctx, "SELECT content FROM batch_file_contents").Scan(&content); err != nil {
				t.Fatal(err)
			}
			_, err = inspectBatchLines(content, nil)
			checkBatchFailure(t, err, 400, "batch_file_too_many_requests")
			next, err := takeOverQueue(ctx, g, old)
			if err != nil || !next.resumed {
				t.Fatal(err)
			}
			calls := 0
			dispatch := func(_ context.Context, _ int, _ string, _ http.Header, body []byte) (int, []byte, http.Header) {
				calls++
				if batchText(parseObject(body)["input"]) != "pending" {
					t.Error("paid line was replayed")
				}
				return 200, []byte("{}"), nil
			}
			if err = g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch); err != nil {
				t.Fatal(err)
			}
			var status string
			var good int
			var file []byte
			err = g.db.QueryRowContext(ctx, `SELECT b.status,b.completed_requests,c.content FROM batch_objects b
    LEFT JOIN batch_objects f ON f.kind='file' AND f.upstream_id=b.output_file_id
    LEFT JOIN batch_file_contents c ON c.batch_object_id=f.id
    WHERE b.id=$1 AND b.failed_requests=0 AND b.runner_id IS NULL AND b.settled_at IS NOT NULL`, old.id).Scan(&status, &good, &file)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus, wantCalls := "completed", 1
			order := []string{"z", "a", "pending"}
			switch tc {
			case "cancelled":
				wantStatus, wantCalls, order = "cancelled", 0, order[:2]
			case "no total", "wrong total":
				wantStatus, wantCalls, order = "failed", 0, nil
			}
			var got []string
			for line := range bytes.SplitSeq(file, []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				got = append(got, batchText(parseObject(line)["custom_id"]))
			}
			if status != wantStatus || good != 2+wantCalls || calls != wantCalls || !slices.Equal(got, order) {
				t.Fatalf("status=%s completed=%d dispatches=%d output=%v", status, good, calls, got)
			}
		})
	}
}
