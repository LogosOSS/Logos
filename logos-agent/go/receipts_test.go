package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPersistedPythonRequestDigest(t *testing.T) {
	raw := `{"session_id":42,"_issued_at":"400","kind":"log","_request_id":"9A712058E0194304BD883E93DF2CF270","payload":{"text":"🚀Г\"<&\n\b\u007f\t/\\x","counts":[null,true,false,-0.0,1e15,1e16,1e-4,9e-5,10.0,777777777777777777777]}}`
	call, err := decodeWrite(strings.NewReader(raw), "add_event")
	if err != nil || call.digest != "f7f90fd52ce7f0f4782b7f3ccd5aaf0e9fbc9b2546f9c46010fd2dd0a701bd0e" || call.id != fixtureID {
		t.Fatal(call, err)
	}
	for _, tc := range []string{"[]", "{}", "null", raw + "{}"} {
		if _, err := decodeWrite(strings.NewReader(tc), "add_event"); err == nil {
			t.Errorf("accepted %q", tc)
		}
	}
}

type receiptFixture struct {
	fixtureStore
	err error
}

func (s receiptFixture) write(context.Context, string, workerWrite) (json.RawMessage, int64, error) {
	return json.RawMessage("null"), 0, s.err
}

func TestWorkerWriteErrorContract(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	body := fmt.Sprintf(`{"_request_id":%q,"_issued_at":%d,"session_id":7,"payload":{},"kind":"log"}`, fixtureID, time.Now().Unix())
	for _, tc := range []struct {
		err    error
		code   int
		marker string
	}{{nil, 200, ""}, {errWriteExpired, 409, "expired-write"}, {errWriteFuture, 409, ""}, {errReceiptConflict, 409, ""},
		{errStaleWorker, 503, ""}, {errTransitionFields, 422, ""}, {errArguments, 422, ""}, {errNotAssigned, 404, ""}, {sql.ErrConnDone, 500, ""}} {
		api.store = receiptFixture{fixtureStore{}, tc.err}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/store/add_event", body))
		if w.Code != tc.code || w.Header().Get("X-Logos-Worker-Error") != tc.marker {
			t.Fatal(w.Result(), w.Body)
		}
	}
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("/worker/v1/store/add_event", "{}"))
	if w.Code != 422 {
		t.Fatal(w.Code)
	}
}
func testReceiptTransactions(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`CREATE TEMP TABLE agent_worker_receipts(worker_id text,request_id uuid,request_digest text,
		result jsonb,created_at timestamptz NOT NULL DEFAULT now(),PRIMARY KEY(worker_id,request_id));
		ALTER TABLE agent_sessions ADD COLUMN tokens_in int, ADD COLUMN tokens_out int, ADD COLUMN reply_attempts int DEFAULT 0, ADD COLUMN reply_posted_at timestamptz;
		ALTER TABLE agent_events ALTER COLUMN ts SET DEFAULT now();`); err != nil {
		t.Fatal(err)
	}
	makeCall := func(id, op, args string, issued int64) workerWrite {
		t.Helper()
		value, err := decodeWrite(strings.NewReader(fmt.Sprintf(`{"_request_id":%q,"_issued_at":%d,%s}`, id, issued, args)), op)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	now := time.Now().Unix()
	call := makeCall(fixtureID, "add_event", `"session_id":1,"kind":"log","payload":{"text":"record once"}`, now)
	result, ring, err := d.write(ctx, "worker", call)
	if err != nil || ring != 1 || string(result) != "null" {
		t.Fatal(string(result), ring, err)
	}
	result, ring, err = d.write(ctx, "worker", call)
	if err != nil || ring != 0 || string(result) != "null" {
		t.Fatal(string(result), ring, err)
	}
	var count int
	if err := d.QueryRow("SELECT count(*) FROM agent_events WHERE payload->>'text'='record once'").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
	for _, tc := range []struct {
		op, args, worker string
		age              int64
		want             error
	}{
		{"add_event", `"session_id":1,"kind":"log","payload":{}`, "worker", 0, errReceiptConflict},
		{"add_event", `"session_id":1,"kind":"log","payload":{}`, "different", -87000, errWriteExpired},
		{"add_event", `"session_id":1,"kind":"log","payload":{}`, "different", 999, errWriteFuture},
		{"add_event", `"session_id":1,"kind":"log","payload":{}`, "different", 0, errNotAssigned},
	} {
		c := makeCall(fixtureID, tc.op, tc.args, now+tc.age)
		if _, _, err := d.write(ctx, tc.worker, c); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", tc.op, err)
		}
	}
	for i, tc := range []struct {
		op, args string
		want     error
	}{
		{"add_event", `"session_id":1,"kind":"unknown","payload":{}`, errArguments},
		{"record_reply_attempt", `"session_id":1,"delivered":true`, nil},
		{"record_reply_attempt", `"session_id":1,"delivered":false`, nil},
		{"abandon_reply", `"session_id":1,"attempts":10`, nil},
		{"update_session_usage", `"session_id":1,"tokens_in":900,"tokens_out":101`, nil},
		{"update_session_usage", `"session_id":1,"tokens_in":9,"tokens_out":20`, nil},
	} {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012x", i*256)
		c := makeCall(id, tc.op, tc.args, now)
		if _, _, err := d.write(ctx, "worker", c); !errors.Is(err, tc.want) {
			t.Fatalf("%s: %v", tc.op, err)
		}
	}
	var in, out, attempts int
	var posted time.Time
	if err := d.QueryRow("SELECT tokens_in,tokens_out,reply_attempts,reply_posted_at FROM agent_sessions WHERE id=1").Scan(&in, &out, &attempts, &posted); err != nil || in != 900 || out != 101 || attempts != 10 || posted.IsZero() {
		t.Fatal(in, out, attempts, posted, err)
	}
	// An expired request that had already committed remains replayable.
	expired := makeCall("00000000-0000-4000-8000-000000000001", "record_reply_attempt", `"session_id":1,"delivered":true`, now-87000)
	if _, err := d.Exec("INSERT INTO agent_worker_receipts (worker_id,request_id,request_digest,result) VALUES ('worker',$1,$2,'true')", expired.id, expired.digest); err != nil {
		t.Fatal(err)
	}
	result, _, err = d.write(ctx, "worker", expired)
	if err != nil || string(result) != "true" {
		t.Fatal(string(result), err)
	}
}

type liveEventStore struct {
	fixtureStore
	notices chan struct{}
}

func (s liveEventStore) write(_ context.Context, _ string, _ workerWrite) (json.RawMessage, int64, error) {
	close(s.notices)
	return json.RawMessage("null"), 7, nil
}
func (s liveEventStore) events(_ context.Context, id, after, limit int64) ([]event, error) {
	select {
	case <-s.notices:
		if after == 0 {
			return []event{{1, id, time.Unix(1, 0).UTC(), "log", json.RawMessage(`{"text":"ready"}`)}}, nil
		}
	default:
	}
	return []event{}, nil
}
func (s liveEventStore) session(ctx context.Context, id int64) (sessionRef, error) {
	select {
	case <-s.notices:
		return sessionRef{Status: "succeeded"}, nil
	default:
		return sessionRef{Status: "running"}, nil
	}
}
