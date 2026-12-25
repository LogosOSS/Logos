package main

import (
	"bytes"
	"log"
	"strings"
	"testing"

	"logos.local/orchestrator/internal/testdb"
)

func TestRejectedOrphanUpdateDoesNotAbortStartup(t *testing.T) {
	db, dsn := testdb.Open(t)
	_, err := db.Exec(`CREATE TABLE providers(provider_type text);
 CREATE TABLE latency_observations(model_name text, provider_id int, tier text, ewma_value float, n int);
 CREATE TABLE log_entry(
  request_id text, result_status text CHECK(result_status IS NULL), timestamp_response timestamptz,
  timestamp_request timestamptz, timeout_s int, error_message text, orchestrator_owner bigint);
 INSERT INTO log_entry(request_id,timestamp_request) VALUES ('abandoned',now()-interval '2 days')`)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGOS_DB_URL", dsn)
	// Stop after owner acquisition and recovery, before opening any listeners.
	t.Setenv("LOGOSNODE_STREAM_MAX_CHUNKS", "0")
	var messages bytes.Buffer
	prior := log.Writer()
	log.SetOutput(&messages)
	defer log.SetOutput(prior)
	err = run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "LOGOSNODE_STREAM_MAX_CHUNKS") {
		t.Fatalf("startup never reached stream configuration: %v", err)
	}
	if !strings.Contains(messages.String(), "cannot reconcile abandoned inference requests") {
		t.Fatalf("missing recovery warning: %s", messages.String())
	}
	if _, err = db.Exec("INSERT INTO providers VALUES ('ollama')"); err != nil {
		t.Fatal(err)
	}
	if err = run(t.Context()); err == nil || !strings.Contains(err.Error(), "legacy ollama") {
		t.Fatalf("owner validation must still fail startup: %v", err)
	}
}
