package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type queueFixture struct {
	fixtureStore
	fault       error
	actor, move string
}

func (f *queueFixture) moveSession(_ context.Context, id int64, move, actor string) error {
	f.move, f.actor = move, actor
	return f.fault
}
func TestQueueMovesRequireAnOperatorAndAQueuedRow(t *testing.T) {
	f := &queueFixture{}
	api := setup(t, f, "/unused")
	run := func(method, path, body string, want int) {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		if w.Code != want {
			t.Fatal(w.Code, w.Body)
		}
	}
	run("POST", "/sessions/4/queue", `{"move":"first"}`, 401)
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	f.fault = sql.ErrNoRows
	run("POST", "/sessions/4/queue", `{"move":"first"}`, 409)
	if f.actor != "dev" || f.move != "first" {
		t.Fatal(f)
	}
	f.fault = unorderableQueue(101)
	run("POST", "/sessions/4/queue", `{"move":"down"}`, 400)
	run("POST", "/sessions/4/queue", `{"move":"last"}`, 422)
	run("GET", "/sessions/4/queue", "", 405)
}
func testQueueAndActivitySQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`UPDATE agent_sessions SET status='failed' WHERE status='queued';
 INSERT INTO agent_sessions(id,status,priority,created_at) VALUES(180,'queued',100,now()),(181,'queued',100,now()),(182,'queued',0,now())`); err != nil {
		t.Fatal(err)
	}
	if err := d.moveSession(ctx, 1, "first", "operator"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	for _, step := range []struct {
		id   int64
		move string
		want string
	}{{182, "first", "182,180,181"}, {182, "down", "180,182,181"}, {181, "up", "180,181,182"}, {180, "first", "180,181,182"}} {
		if err := d.moveSession(ctx, step.id, step.move, "operator"); err != nil {
			t.Fatal(err)
		}
		var order string
		if err := d.QueryRow("SELECT string_agg(id::text,',' ORDER BY priority DESC,created_at,id) FROM agent_sessions WHERE status='queued'").Scan(&order); err != nil || order != step.want {
			t.Fatal(order, err)
		}
	}
	if _, err := d.Exec(`INSERT INTO agent_sessions(id,status,priority,created_at) SELECT v,'queued',50,now() FROM generate_series(200,297) v`); err != nil {
		t.Fatal(err)
	}
	var full unorderableQueue
	if err := d.moveSession(ctx, 297, "first", "operator"); !errors.As(err, &full) || full != 101 {
		t.Fatal(err)
	}
	if _, err := d.Exec("DELETE FROM agent_sessions WHERE id>=180"); err != nil {
		t.Fatal(err)
	}
	run := func(seq int, owner, count, pct, reported string) error {
		body := fmt.Sprintf(`{"_request_id":"00000000-cc00-4001-8000-%012x","_issued_at":%d,"session_id":1,"count":%s,"percent":%s,"elapsed":8,"reported":%s}`, seq, time.Now().Unix(), count, pct, reported)
		call, err := decodeWrite(strings.NewReader(body), "record_session_activity")
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = d.write(ctx, owner, call)
		return err
	}
	if err := run(1, "worker", "5", "22", `"2026-02-01T10:00:00Z"`); err != nil {
		t.Fatal(err)
	}
	if err := run(2, "worker", "8", "3", `"2025-01-01T00:00:00Z"`); err != nil {
		t.Fatal(err)
	}
	if err := run(3, "other", "23", "100", "null"); !errors.Is(err, errNotAssigned) {
		t.Fatal(err)
	}
	if err := run(4, "worker", "2", "20", `"bad"`); !errors.Is(err, errArguments) {
		t.Fatal(err)
	}
	var children, progress int
	if err := d.QueryRow("SELECT subagent_count,progress_percent FROM agent_sessions WHERE id=1").Scan(&children, &progress); err != nil || children != 8 || progress != 22 {
		t.Fatal(children, progress, err)
	}
}
