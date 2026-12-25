package main

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func checkBatchReconciliationWindow(t *testing.T, k gatewayKey) {
	ctx := t.Context()
	db := queueTestDatabase(t)
	g := Gateway{db: db}
	// The seventh check cannot reach a provider. It must still give up its
	// place, just like the other 49 entries that are still in progress.
	_, err := db.ExecContext(ctx, `INSERT INTO batch_objects(kind,execution,upstream_id,provider_id,api_key_id,team_id,user_id,status,updated_at)
 SELECT 'batch','provider','pending-'||i,CASE WHEN i=7 THEN 2147483647 ELSE $1::int END,
 $1,$2,$3,'in_progress',now()-(52-i)*interval '1 minute' FROM generate_series(1,51) i`, k.id, k.team, k.user)
	if err != nil {
		t.Fatal(err)
	}
	var lastID int
	if err := db.QueryRowContext(ctx, `SELECT id FROM batch_objects WHERE upstream_id='pending-51'`).Scan(&lastID); err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("batch-%d-", lastID)
	t.Cleanup(func() {
		if _, err := db.Exec("DELETE FROM log_entry WHERE api_key_id=$1 AND request_id IN ($2,$3)", k.id, prefix+"entry-a", prefix+"entry-b"); err != nil {
			t.Error(err)
		}
	})
	seen := map[string]int{}
	g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
		path := r.URL.Path
		seen[path]++
		var body string
		switch {
		case path == "/v1/batches/pending-51":
			body = `{"id":"pending-51","status":"completed","output_file_id":"last-output"}`
		case strings.HasPrefix(path, "/v1/batches/pending-"):
			body = `{"status":"in_progress"}`
		case path == "/v1/files/last-output/content":
			body = `{"custom_id":"entry-a","response":{"status_code":200,"body":{"model":"ci-model","usage":{"input_tokens":3}}}}
{"custom_id":"entry-b","response":{"status_code":200,"body":{"model":"ci-model","usage":{"input_tokens":5}}}}`
		default:
			return nil, fmt.Errorf("unexpected operation %s", path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	if err := g.reconcileBatches(ctx); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 49 || seen["/v1/batches/pending-51"] != 0 || seen["/v1/batches/pending-7"] != 0 {
		t.Fatal("unexpected first reconciliation window")
	}
	var rotated int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM batch_objects WHERE status='in_progress' AND settled_at IS NULL
 AND updated_at>(SELECT updated_at FROM batch_objects WHERE upstream_id='pending-51')`).Scan(&rotated)
	if err != nil || rotated != 50 {
		t.Fatalf("rotated=%d, err=%v", rotated, err)
	}
	for range 2 {
		if err := g.reconcileBatches(ctx); err != nil {
			t.Fatal(err)
		}
		var settled bool
		err = db.QueryRowContext(ctx, `SELECT status='completed' AND settled_at IS NOT NULL AND settlement_lease_expires_at IS NULL
 AND (SELECT count(*) FROM log_entry WHERE api_key_id=$2 AND request_id IN ($3,$4) AND cost_finalized AND result_status='success')=2
 FROM batch_objects WHERE id=$1`, lastID, k.id, prefix+"entry-a", prefix+"entry-b").Scan(&settled)
		if err != nil || !settled || seen["/v1/batches/pending-51"] != 1 || seen["/v1/files/last-output/content"] != 1 {
			t.Fatalf("last batch settled=%t err=%v", settled, err)
		}
	}
}
