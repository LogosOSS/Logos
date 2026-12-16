package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueueRateLimitRetryAndCancellation(t *testing.T) {
	var calls atomic.Int32
	slots := make(chan struct{}, 1)
	line := queueLine{"task", "/v1/embeddings", json.RawMessage(`{"model":"m"}`)}
	run := func(ctx context.Context, key int, path string, h http.Header, raw []byte) (int, []byte, http.Header) {
		if key != 123 || path != line.path || h.Get("Logos-Logging") != "FULL" {
			t.Fatal("lost batch identity or logging level")
		}
		if calls.Add(1) == 1 {
			return 429, nil, http.Header{"Retry-After": {"0.002"}}
		}
		return 200, []byte(`{"x":2}`), nil
	}
	b := queueLease{key: gatewayKey{id: 123}, logLevel: "FULL", deadline: time.Now().Add(time.Hour)}
	status, raw, ok := runQueueLine(t.Context(), t.Context(), b, line, slots, run)
	if !ok || status != 200 || string(raw) != `{"x":2}` || calls.Load() != 2 {
		t.Fatalf("status %d after %d attempts", status, calls.Load())
	}
	admit, cancel := context.WithCancel(t.Context())
	defer cancel()
	run = func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		cancel()
		return 429, nil, http.Header{"Retry-After": {"120"}}
	}
	if _, _, ok = runQueueLine(t.Context(), admit, b, line, slots, run); ok {
		t.Fatal("a stopped 429 should not produce a checkpoint")
	}
}

func queueTestDatabase(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated PostgreSQL test database")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var dedicated bool
	if err := admin.QueryRow(`SELECT current_database() IN ('logos_gateway_test','logos_gateway_selection_test') AND EXISTS(SELECT FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&dedicated); err != nil || !dedicated {
		t.Fatal("dedicated gateway fixture required", err)
	}
	schema := strings.ReplaceAll(queueID("worker_test"), "-", "_")
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, err := admin.Exec("DROP SCHEMA " + schema + " CASCADE")
		if err != nil {
			t.Error(err)
		}
	})
	for _, table := range []string{"batch_objects", "batch_file_contents", "batch_line_results"} {
		if _, err := admin.Exec("CREATE TABLE " + schema + "." + table + " (LIKE public." + table + " INCLUDING ALL)"); err != nil {
			t.Fatal(err)
		}
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema+",public")
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestRetiringInstanceHandsTheBatchOver(t *testing.T) {
	g := &Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	k := gatewayKey{id: 501, team: 501, user: 501}
	content := `{"custom_id":"a","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"a"}}
{"custom_id":"b","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"b"}}
`
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	file := queueID("file")
	if err := storeQueueFile(ctx, tx, k, file, "input.jsonl", "batch", []byte(content), []string{"m"}); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO batch_objects(kind,upstream_id,execution,api_key_id,team_id,user_id,input_file_id,endpoint,status,completion_window,total_requests)
		VALUES('batch',$1,'logos',501,501,501,$2,'/v1/embeddings','validating','24h',2)`, queueID("batch"), file); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	b, err := g.claimQueue(ctx, 60)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		calls.Add(1)
		// The deployer takes this instance out of service while the first line runs.
		g.deploy.leave()
		time.Sleep(50 * time.Millisecond)
		return 200, []byte(`{"usage":{"total_tokens":2}}`), nil
	}
	if err := g.runQueue(ctx, b, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	var status string
	var held bool
	var done int
	if err := g.db.QueryRowContext(ctx, `SELECT status,runner_id IS NOT NULL,completed_requests FROM batch_objects WHERE id=$1`, b.id).Scan(&status, &held, &done); err != nil {
		t.Fatal(err)
	}
	if status != "in_progress" || held || done != 1 || calls.Load() != 1 {
		t.Fatalf("status=%s held=%t done=%d calls=%d", status, held, done, calls.Load())
	}
	if next, err := g.claimQueue(ctx, 60); err != nil || next.id != b.id {
		t.Fatalf("the next instance cannot go on at once: %v", err)
	}
}

func TestQueuePostgresRecoveryAndTerminalFiles(t *testing.T) {
	g := &Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	k := gatewayKey{id: 501, team: 501, user: 501}
	newBatch := func(content string) int64 {
		t.Helper()
		tx, err := g.db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		file := queueID("file")
		if err := storeQueueFile(ctx, tx, k, file, "input.jsonl", "batch", []byte(content), []string{"m"}); err != nil {
			t.Fatal(err)
		}
		var id int64
		err = tx.QueryRowContext(ctx, `INSERT INTO batch_objects(kind,upstream_id,execution,api_key_id,team_id,user_id,input_file_id,endpoint,status,completion_window,total_requests)
			VALUES('batch',$1,'logos',501,501,501,$2,'/v1/embeddings','validating','24h',2) RETURNING id`, queueID("batch"), file).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return id
	}
	content := `{"custom_id":"a","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"a"}}
{"custom_id":"b","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"b"}}
`
	id := newBatch(content)
	old, err := g.claimQueue(ctx, 3)
	if err != nil || old.id != id {
		t.Fatalf("claim: %v", err)
	}
	if _, err := g.claimQueue(ctx, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("claimed live lease: %v", err)
	}
	row, failed := queueResult("b", 403, []byte(`{"error":{"message":"excluded"}}`))
	if _, err := g.checkpointQueue(ctx, old, "b", row, failed, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.ExecContext(ctx, `UPDATE batch_objects SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	next, err := g.claimQueue(ctx, 3)
	if err != nil || next.id != id || old.runner == next.runner {
		t.Fatalf("could not resume: %v", err)
	}
	if _, err := g.checkpointQueue(ctx, old, "a", row, false, 3); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("old owner published a checkpoint: %v", err)
	}
	var calls atomic.Int32
	dispatch := func(_ context.Context, key int, path string, _ http.Header, body []byte) (int, []byte, http.Header) {
		calls.Add(1)
		if key != 501 || path != "/v1/embeddings" || !strings.Contains(string(body), `"input":"a"`) {
			t.Errorf("dispatched wrong line: %s", body)
		}
		return 200, []byte(`{"usage":{"total_tokens":2}}`), nil
	}
	if err := g.runQueue(ctx, next, 3, make(chan struct{}, 2), dispatch); err != nil {
		t.Fatal(err)
	}
	var got []byte
	var status string
	var okCount, failCount int
	check := func(id int64) {
		t.Helper()
		if err := g.db.QueryRowContext(ctx, `SELECT b.status,b.completed_requests,b.failed_requests,c.content FROM batch_objects b
			JOIN batch_objects f ON f.upstream_id=b.output_file_id AND f.kind='file'
			JOIN batch_file_contents c ON c.batch_object_id=f.id WHERE b.id=$1 AND b.runner_id IS NULL AND b.settled_at IS NOT NULL`, id).Scan(&status, &okCount, &failCount, &got); err != nil {
			t.Fatal(err)
		}
	}
	check(id)
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(got)), "\n") {
		var row struct {
			CustomID string `json:"custom_id"`
		}
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, row.CustomID)
	}
	if status != "completed" || okCount != 1 || failCount != 1 || calls.Load() != 1 || strings.Join(ids, ",") != "a,b" {
		t.Fatalf("status=%s ok=%d failed=%d calls=%d ids=%v", status, okCount, failCount, calls.Load(), ids)
	}
	for _, term := range []struct{ status, update string }{
		{"cancelled", "cancel_requested=true,status='cancelling'"},
		{"expired", "created_at=now()-interval '25 hours'"},
	} {
		id := newBatch(content)
		if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET "+term.update+" WHERE id=$1", id); err != nil {
			t.Fatal(err)
		}
		b, err := g.claimQueue(ctx, 3)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.runQueue(ctx, b, 3, make(chan struct{}, 1), dispatch); err != nil {
			t.Fatal(err)
		}
		check(id)
		if status != term.status || okCount+failCount != 0 || len(got) != 0 || calls.Load() != 1 {
			t.Fatalf("invalid terminal result: %s %d %d", status, okCount, failCount)
		}
	}
}
