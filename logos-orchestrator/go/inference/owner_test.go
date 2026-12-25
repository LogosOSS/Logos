package inference

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/internal/testdb"
)

func TestClaimWaitsForWebserviceMigration(t *testing.T) {
	db, dsn := testdb.Open(t)
	if _, err := db.Exec("CREATE TABLE providers(provider_type text); CREATE TABLE log_entry(request_id text)"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		owner, err := ClaimRequestOwner(ctx, dsn)
		if owner != nil {
			owner.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		t.Fatalf("claimed before the migration finished: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if _, err := db.Exec("ALTER TABLE log_entry ADD COLUMN orchestrator_owner bigint"); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestOwnerSchemaWaitStopsOnShutdown(t *testing.T) {
	db, _ := testdb.Open(t)
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := waitForOwnerSchema(ctx, conn); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("missing schema did not respect startup deadline: %v", err)
	}
}

func TestRecoveryKeepsLiveReplicaAndGatewayRows(t *testing.T) {
	db, dsn := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE providers(provider_type text); CREATE TABLE log_entry(
  request_id text, result_status text,timestamp_response timestamptz, timestamp_request timestamptz default now(),
  timeout_s int, error_message text,orchestrator_owner bigint)`)
	if err != nil {
		t.Fatal(err)
	}
	claim := func() *RequestOwner {
		o, err := ClaimRequestOwner(t.Context(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	live, ended := claim(), claim()
	defer live.Close()
	_, err = db.Exec(`INSERT INTO log_entry(request_id,orchestrator_owner,timestamp_request) VALUES
 ('live',$1,now()),('crashed',$2,now()),('gw-untouched',NULL,now()-interval '2 days'),
 ('legacy-expired',NULL,now()-interval '2 days'),('legacy-current',NULL,now())`, live.ID, ended.ID)
	if err != nil {
		ended.Close()
		t.Fatal(err)
	}
	// The second owner is still live. Recovering another replica must keep
	// its requests pending, even when the owner ID differs from our own.
	var messages bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&messages)
	defer log.SetOutput(prior)
	err = live.Recover(t.Context(), db)
	var pending bool
	if err == nil {
		err = db.QueryRow("SELECT result_status IS NULL AND timestamp_response IS NULL FROM log_entry WHERE request_id='crashed'").Scan(&pending)
	}
	ended.Close()
	if !strings.Contains(messages.String(), "Closed 1 request log(s)") {
		t.Fatal("expected only the expired legacy request", messages.String(), err)
	}
	if err != nil || !pending {
		t.Fatal("request of a live peer was lost", err)
	}
	// Closing the connection does not wait for PostgreSQL to release the
	// session lock. Observe the release before simulating the next recovery
	// cycle. This statement releases its own lock at transaction end.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, "SELECT pg_advisory_xact_lock($1::bigint)", ended.ID); err != nil {
		t.Fatal("owner lock was not released", err)
	}
	for i := range 2 {
		messages.Reset()
		if err := live.Recover(t.Context(), db); err != nil {
			t.Fatal(err)
		}
		if i == 0 && !strings.Contains(messages.String(), "Closed 1 request log(s)") {
			t.Fatal("expected only the crashed replica's request", messages.String())
		}
		if i == 1 && strings.Contains(messages.String(), "request log(s)") {
			t.Fatal("empty sweep reported closed requests", messages.String())
		}
	}
	var got string
	if err := db.QueryRow("SELECT string_agg(request_id,',' ORDER BY request_id) FROM log_entry WHERE result_status='error' AND timestamp_response IS NOT NULL").Scan(&got); err != nil || got != "crashed,legacy-expired" {
		t.Fatal(got, err)
	}
	var reason string
	if err := db.QueryRow("SELECT error_message FROM log_entry WHERE request_id='crashed'").Scan(&reason); err != nil || reason != "Orchestrator restarted before the request finished" {
		t.Fatal("missing failure explanation", reason, err)
	}
	if _, err := db.Exec("INSERT INTO providers VALUES ('ollama')"); err != nil {
		t.Fatal(err)
	}
	if o, err := ClaimRequestOwner(t.Context(), dsn); err == nil {
		o.Close()
		t.Fatal("admitted a dropped provider type")
	}
}

func TestRecoveryCountsRowsAndPreservesEarlierErrors(t *testing.T) {
	db, _ := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE log_entry(
  request_id text, result_status text,timestamp_response timestamptz, timestamp_request timestamptz,
  timeout_s int, error_message text,orchestrator_owner bigint);
 INSERT INTO log_entry(request_id,timestamp_request,error_message)
 SELECT i::text,now()-interval '2 days','original error' FROM generate_series(1,42) AS i`)
	if err != nil {
		t.Fatal(err)
	}
	var messages bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&messages)
	defer log.SetOutput(prior)
	owner := RequestOwner{ID: -1}
	owner.TryRecover(t.Context(), db)
	if !strings.Contains(messages.String(), "Closed 42 request log(s)") {
		t.Fatal(messages.String())
	}
	var count int
	if err := db.QueryRow("SELECT count(*) FROM log_entry WHERE result_status='error' AND error_message='original error' AND timestamp_response IS NOT NULL").Scan(&count); err != nil || count != 42 {
		t.Fatal("lost original errors", count, err)
	}
}
