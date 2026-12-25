package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const queuedBatchInvalidID = `{"custom_id":"a\u0000b","method":"POST","url":"/v1/embeddings","body":{"model":"m","input":"test"}}`

func TestQueuedBatchJSONCustomID(t *testing.T) {
	fields := parseObject([]byte(`{"endpoint":"/v1/embeddings","completion_window":"24h"}`))
	catalog := map[string]batchModel{"m": {name: "m"}}
	input := []byte(queuedBatchInvalidID)
	_, _, err := validateQueueInput(input, fields, catalog)
	var invalid *batchError
	if !errors.As(err, &invalid) || invalid.status != 400 || invalid.code != "invalid_batch_line" {
		t.Fatalf("expected invalid_batch_line for a NUL in custom_id, got %v", err)
	}
	if _, err := queueInput(input, 0); err == nil {
		t.Fatal("a previously stored file with an invalid custom_id reached dispatch")
	}
	literal := strings.Replace(string(input), `a\u0000b`, `a\\u0000b`, 1)
	lines, err := queueInput([]byte(literal), 0)
	if err != nil || len(lines) != 1 || lines[0].customID != `a\u0000b` {
		t.Fatalf("literal backslash in custom_id was not preserved: %v", err)
	}
}

func TestQueuedBatchJSONInvalidIDOnResumePostgres(t *testing.T) {
	g := &Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	id := insertTestQueue(t, g, queuedBatchInvalidID)
	old, err := g.claimQueue(ctx, 60)
	if err != nil || old.id != id {
		t.Fatalf("claim: %v", err)
	}
	next, err := takeOverQueue(ctx, g, old)
	if err != nil || !next.resumed {
		t.Fatalf("resume: %v", err)
	}
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		t.Error("dispatched a line with an invalid custom_id")
		return 200, []byte("{}"), nil
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	var failed bool
	err = g.db.QueryRowContext(ctx, `SELECT status='failed' AND output_file_id IS NULL
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
 FROM batch_objects WHERE id=$1`, id).Scan(&failed)
	if err != nil || !failed {
		t.Fatalf("invalid input was not rejected before dispatch: %v", err)
	}
}

func TestQueuedBatchJSONInvalidResponseKeys(t *testing.T) {
	for _, body := range []string{
		`{"data":[{"a\u0000b":"one"}]}`,
		`{"data":[{"ab":"first","a\u0000b":"second"}]}`,
		`{"data":[{"a\u0000b":"first","ab":"second"}]}`,
	} {
		raw, failed := queueResult("sample", 200, []byte(body))
		row := parseObject(raw)
		if !failed || batchText(row["custom_id"]) != "sample" || batchText(parseObject(row["error"])["message"]) == "" {
			t.Fatalf("unrepresentable response key was not reported as a failed line: %s", raw)
		}
	}
}

func TestQueuedBatchJSONCheckpointPostgres(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "success,collision,failure")
	ctx := t.Context()
	var next queueLease
	calls := map[string]int{}
	dispatch := func(op context.Context, _ int, _ string, _ http.Header, input []byte) (int, []byte, http.Header) {
		id := batchText(parseObject(input)["input"])
		calls[id]++
		if id == "collision" {
			return 200, []byte(`{"ab":"first","a\u0000b":"second"}`), nil
		}
		if id == "success" {
			return 200, []byte(`{"data":[{"text":"a\u0000b","literal":"a\\u0000b","n":9007199254740993}]}`), nil
		}
		// Transfer after the first two checkpoints and before the last result
		// is written. Both paths must leave the new owner a durable row.
		var err error
		next, err = takeOverQueue(op, g, old)
		if err != nil {
			t.Error(err)
		}
		return 500, []byte(`{"error":{"message":"bad\u0000 input"}}`), nil
	}
	slots := make(chan struct{}, 1)
	if err := g.runQueue(ctx, old, 60, slots, dispatch); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected only the lease transfer, got %v", err)
	}
	if err := g.runQueue(ctx, next, 60, slots, dispatch); err != nil {
		t.Fatal(err)
	}
	if calls["success"] != 1 || calls["collision"] != 1 || calls["failure"] != 1 {
		t.Fatalf("unexpected dispatch counts after recovery: %v", calls)
	}
	var content []byte
	err := g.db.QueryRowContext(ctx, `SELECT c.content FROM batch_objects b
 JOIN batch_objects f ON f.upstream_id=b.output_file_id AND f.kind='file'
 JOIN batch_file_contents c ON c.batch_object_id=f.id
 WHERE b.id=$1 AND b.status='completed' AND b.completed_requests=1 AND b.failed_requests=2
 AND b.settled_at IS NOT NULL`, old.id).Scan(&content)
	if err != nil {
		t.Fatal(err)
	}
	checkQueuedOutput(t, content)
}

func checkQueuedOutput(t *testing.T, content []byte) {
	t.Helper()
	rows := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(rows) != 3 {
		t.Fatalf("expected three output lines, got %d", len(rows))
	}
	ok, collision, failed := parseObject([]byte(rows[0])), parseObject([]byte(rows[1])), parseObject([]byte(rows[2]))
	if batchText(collision["custom_id"]) != "collision" || parseObject(collision["error"]) == nil {
		t.Fatal("conflicting response keys did not produce an explicit line error")
	}
	if batchText(ok["custom_id"]) != "success" || string(ok["error"]) != "null" || batchText(failed["custom_id"]) != "failure" {
		t.Fatal("unexpected output order or failure status")
	}
	response := parseObject(ok["response"])
	items := arrayOf(parseObject(response["body"])["data"])
	if string(response["status_code"]) != "200" || len(items) != 1 {
		t.Fatal("missing success response")
	}
	item := parseObject(items[0])
	if batchText(item["text"]) != "ab" || batchText(item["literal"]) != `a\u0000b` || string(item["n"]) != "9007199254740993" {
		t.Fatal("NUL handling corrupted the success response")
	}
	response = parseObject(failed["response"])
	message := parseObject(parseObject(response["body"])["error"])["message"]
	if string(response["status_code"]) != "500" || batchText(message) != "bad input" || batchText(parseObject(failed["error"])["message"]) != "bad input" {
		t.Fatal("NUL handling corrupted the provider error")
	}
}

func TestQueuedBatchJSONOverflowPostgres(t *testing.T) {
	g, lease, _ := claimedTestQueue(t, "too-big,remaining")
	ctx := t.Context()
	calls := 0
	dispatch := func(_ context.Context, _ int, _ string, _ http.Header, input []byte) (int, []byte, http.Header) {
		calls++
		if batchText(parseObject(input)["input"]) == "too-big" {
			// Valid JSON outside the range of PostgreSQL numeric.
			return 200, []byte(`{"measurement":1e131072}`), nil
		}
		return 200, []byte(`{"data":[]}`), nil
	}
	if err := g.runQueue(ctx, lease, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	var saved bool
	err := g.db.QueryRowContext(ctx, `SELECT status='completed' AND completed_requests=1 AND failed_requests=1 AND
 EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1 AND custom_id='too-big'
 AND row#>>'{error,message}' IS NOT NULL AND row#>>'{response,status_code}'='502')
 FROM batch_objects WHERE id=$1`, lease.id).Scan(&saved)
	if err != nil || !saved || calls != 2 {
		t.Fatalf("saved=%t, calls=%d, err=%v", saved, calls, err)
	}
}

func TestQueuedBatchJSONOverflowOnTransferPostgres(t *testing.T) {
	g, old, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	var next queueLease
	calls := 0
	dispatch := func(op context.Context, _ int, _ string, _ http.Header, _ []byte) (int, []byte, http.Header) {
		calls++
		if calls == 1 {
			var err error
			next, err = takeOverQueue(op, g, old)
			if err != nil {
				t.Error(err)
			}
		}
		return 200, []byte(`{"metric":1e131072}`), nil
	}
	slots := make(chan struct{}, 1)
	if err := g.runQueue(ctx, old, 60, slots, dispatch); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected lease transfer: %v", err)
	}
	if err := g.runQueue(ctx, next, 60, slots, dispatch); err != nil {
		t.Fatal(err)
	}
	var saved bool
	err := g.db.QueryRowContext(ctx, `SELECT status='completed' AND completed_requests=0 AND failed_requests=1 AND
 EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1 AND custom_id='a'
 AND row#>>'{response,status_code}'='502') FROM batch_objects WHERE id=$1`, old.id).Scan(&saved)
	if err != nil || !saved || calls != 1 {
		t.Fatalf("saved=%t, calls=%d, err=%v", saved, calls, err)
	}
}

func TestQueuedBatchJSONIndependentDatabaseErrorPostgres(t *testing.T) {
	g, b, _ := claimedTestQueue(t, "a")
	ctx := t.Context()
	_, err := g.db.ExecContext(ctx, `CREATE FUNCTION reject_valid_result() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN
  IF NEW.row->'error' = 'null'::jsonb THEN
    RAISE EXCEPTION 'counter overflow' USING ERRCODE='22003';
  END IF;
  RETURN NEW;
 END $$;
 CREATE TRIGGER reject_checkpoint BEFORE INSERT ON batch_line_results
 FOR EACH ROW EXECUTE FUNCTION reject_valid_result()`)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		return 200, []byte(`{"valid":true}`), nil
	}
	err = g.runQueue(ctx, b, 60, make(chan struct{}, 1), dispatch)
	var pg interface{ SQLState() string }
	if !errors.As(err, &pg) || pg.SQLState() != "22003" {
		t.Fatalf("database error replaced by a line error: %v", err)
	}
	var waiting bool
	err = g.db.QueryRowContext(ctx, `SELECT status='in_progress' AND finished_at IS NULL
 AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1) FROM batch_objects WHERE id=$1`, b.id).Scan(&waiting)
	if err != nil || !waiting {
		t.Fatalf("batch cannot resume: %v", err)
	}
}

func TestQueuedBatchJSONLegacyInputKeepsFinishedLinesPostgres(t *testing.T) {
	for _, path := range []string{"/v1/embeddings", "/v1/images/generations"} {
		t.Run(path, func(t *testing.T) { checkLegacyQueueOutput(t, path) })
	}
}

func checkLegacyQueueOutput(t *testing.T, path string) {
	t.Helper()
	g := &Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	line := func(id string) string { return strings.Replace(queuedBatchInvalidID, `a\u0000b`, id, 1) }
	content := strings.Join([]string{line("z"), queuedBatchInvalidID, line("a"), line("pending")}, "\n")
	content = strings.ReplaceAll(content, "/v1/embeddings", path)
	id := insertTestQueue(t, g, content)
	if _, err := g.db.ExecContext(ctx, "UPDATE batch_objects SET endpoint=$2 WHERE id=$1", id, path); err != nil {
		t.Fatal(err)
	}
	old, err := g.claimQueue(ctx, 60)
	if err != nil || old.id != id {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "z"} {
		row, failed := queueResult(key, http.StatusOK, []byte(`{"answer":"stored"}`))
		if _, err := g.checkpointQueue(ctx, old, key, row, failed, 60); err != nil {
			t.Fatal(err)
		}
	}
	next, err := takeOverQueue(ctx, g, old)
	if err != nil {
		t.Fatal(err)
	}
	dispatch := func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header) {
		t.Error("invalid historical input reached dispatch")
		return 200, nil, nil
	}
	if err := g.runQueue(ctx, next, 60, make(chan struct{}, 1), dispatch); err != nil {
		t.Fatal(err)
	}
	var file []byte
	var owner batchOwner
	var size int
	err = g.db.QueryRowContext(ctx, `SELECT c.content,f.id,f.size_bytes FROM batch_objects b
 JOIN batch_objects f ON f.upstream_id=b.output_file_id AND f.kind='file'
 JOIN batch_file_contents c ON c.batch_object_id=f.id
 WHERE b.id=$1 AND b.status='failed' AND b.completed_requests=2 AND b.failed_requests=0`, id).Scan(&file, &owner.id, &size)
	if err != nil {
		t.Fatal("missing paid results", err)
	}
	if path == "/v1/images/generations" {
		owner.data = parseObject([]byte(`{"size_bytes":` + strconv.Itoa(size) + `}`))
		w := httptest.NewRecorder()
		if err := g.streamImageResults(ctx, w, owner); err != nil {
			t.Fatal(err)
		}
		file = w.Body.Bytes()
	}
	if size != len(file) {
		t.Fatalf("advertised %d bytes, received %d", size, len(file))
	}
	lines := strings.Split(strings.TrimSpace(string(file)), "\n")
	if len(lines) != 2 || batchText(parseObject([]byte(lines[0]))["custom_id"]) != "z" || batchText(parseObject([]byte(lines[1]))["custom_id"]) != "a" {
		t.Fatal("lost original result order")
	}
}

func TestQueuedBatchJSONInvalidUTF8(t *testing.T) {
	body := []byte("{\"answer\":\"a\xffb\"}")
	row, failed := queueResult("sample", 200, body)
	if !failed || batchText(parseObject(parseObject(row)["error"])["message"]) == "" {
		t.Fatal("invalid UTF-8 reached checkpoint as a successful response")
	}
}

func TestQueuedBatchJSONTextAndArray(t *testing.T) {
	plain, failed := queueResult("text", 200, []byte("ab\x00cd"))
	if failed || batchText(parseObject(parseObject(plain)["response"])["body"]) != "abcd" {
		t.Fatal("NUL in a plain response was not removed")
	}
	raw, failed := queueResult("list", 200, []byte(`["a\u0000b",null,true,42]`))
	if failed || string(parseObject(parseObject(raw)["response"])["body"]) != `["ab",null,true,42]` {
		t.Fatal("changed the shape or values in an array")
	}
}

func TestQueuedBatchJSONPreservesPlainErrorStatus(t *testing.T) {
	row, failed := queueResult("sample", 503, []byte("offline \xff"))
	response := parseObject(parseObject(row)["response"])
	if !failed || string(response["status_code"]) != "503" || batchText(response["body"]) != "offline \ufffd" {
		t.Fatal("plain error lost its provider status or replacement character")
	}
}
