package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lib/pq"
	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/internal/testdb"
	"logos.local/orchestrator/protocols"
)

func TestRequestedAliasRecordsOnlyDistinctSubmittedNames(t *testing.T) {
	for _, tc := range []struct{ submitted, payload, want string }{
		{"", "direct-alias", "direct-alias"},
		{"", "fixture", ""},
		{"fixture", "fixture", ""},
		{"job-alias", "fixture", "job-alias"},
		{"logos-v1", "fixture", "logos-v1"},
	} {
		ctx := t.Context()
		if tc.submitted != "" {
			ctx = protocols.WithJobRequestedModel(ctx, tc.submitted)
		}
		if got := requestedAlias(ctx, tc.payload, "fixture"); got != tc.want {
			t.Errorf("submitted %q, payload %q: alias %q, want %q", tc.submitted, tc.payload, got, tc.want)
		}
	}
}

func TestLedgerConsentAndConcurrentSettlement(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated orchestrator test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatalf("expected isolated ledger test database, got %q: %v", database, err)
	}
	ctx := t.Context()
	s := ledger{db: db}
	stamp := fmt.Sprintf("ledger-test-%d", time.Now().UnixNano())
	var key identity.Caller
	var model, provider int64
	if err := db.QueryRow("INSERT INTO api_keys(key_value,name) VALUES($1,$1) RETURNING id", stamp).Scan(&key.ID); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM api_keys WHERE id=$1", key.ID)
	if err := db.QueryRow("INSERT INTO models(name) VALUES($1) RETURNING id", stamp).Scan(&model); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM models WHERE id=$1", model)
	if err := db.QueryRow("INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id", stamp).Scan(&provider); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM providers WHERE id=$1", provider)
	for _, tc := range []struct {
		name, consent    string
		payload          json.RawMessage
		full, storeInput bool
	}{
		{"billing", "", json.RawMessage(`{"private":"prompt"}`), false, false},
		{"full", "FULL", json.RawMessage(`{"private":"prompt"}`), true, true},
		{"unrepresentable input", "FULL", json.RawMessage(`{"private":"\u0000"}`), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key.LogLevel = "BILLING"
			r := httptest.NewRequest("POST", "/v1/completions", nil)
			r.Header.Set("Logos-Logging", tc.consent)
			r.Header.Set("Authorization", "private-token")
			r.Header.Set("Cookie", "private-cookie")
			r.Header.Set("X-Api-Key", "private-key")
			r.Header.Set("X-Trace", "trace-id")
			rec, err := s.begin(ctx, key, r, tc.payload, "192.0.2.1", time.Now().UTC(), time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Exec("DELETE FROM log_entry WHERE id=$1", rec.id)
			rec.requested = requestedAlias(protocols.WithJobRequestedModel(ctx, "fixture-alias"), stamp, stamp)
			attempt := (&API{}).prepareEffort(stamp, map[string]any{"reasoning_effort": "high"}, &rec)
			if !attempt.adapt([]byte("reasoning effort: supported levels are low, medium, xhigh")) {
				t.Fatal("did not adapt")
			}
			if err = s.routed(ctx, rec, model, provider, true, true); err != nil {
				t.Fatal(err)
			}
			out := observation{counts: billingcounts.Counts{"prompt_tokens": 7, "completion_tokens": 4, "total_tokens": 11}, response: json.RawMessage(`{"content":"reply"}`)}
			if err := s.settle(ctx, rec, out, "invalid-status", ""); err == nil {
				t.Fatal("expected invalid status to roll back")
			}
			var group sync.WaitGroup
			for range 4 {
				group.Go(func() {
					if err := s.settle(ctx, rec, out, "success", ""); err != nil {
						t.Error(err)
					}
				})
			}
			group.Wait()
			var alias, effort string
			if err := db.QueryRow("SELECT requested_model,reasoning_effort FROM log_entry WHERE id=$1", rec.id).Scan(&alias, &effort); err != nil || alias != "fixture-alias" || effort != "xhigh" {
				t.Fatalf("metadata %s %s: %v", alias, effort, err)
			}
			var finalized, admitted, cold, hasInput, hasResponse, hasIP bool
			var status, headers string
			var entries, total int
			if err := db.QueryRow(`SELECT cost_finalized,rate_limit_admitted,was_cold_start,result_status::text,input_payload IS NOT NULL,response_payload IS NOT NULL,client_ip IS NOT NULL,coalesce(headers::text,''), (SELECT count(*) FROM usage_tokens WHERE log_entry_id=l.id),(SELECT u.token_count FROM usage_tokens u JOIN token_types tt ON tt.id=u.type_id WHERE u.log_entry_id=l.id AND tt.name='total_tokens') FROM log_entry l WHERE l.id=$1 AND model_id=$2 AND provider_id=$3`, rec.id, model, provider).Scan(&finalized, &admitted, &cold, &status, &hasInput, &hasResponse, &hasIP, &headers, &entries, &total); err != nil {
				t.Fatal(err)
			}
			if !finalized || !admitted || !cold || status != "success" || hasInput != tc.storeInput || hasResponse != tc.full || hasIP != tc.full || entries != 3 || total != 11 {
				t.Fatalf("incorrect ledger: %v %v %s %v %v %v %d %d", finalized, admitted, status, hasInput, hasResponse, hasIP, entries, total)
			}
			if strings.Contains(headers, "private-") || strings.Contains(headers, "trace-id") != tc.full || strings.Count(headers, "[REDACTED]") != map[bool]int{true: 3, false: 0}[tc.full] {
				t.Fatalf("unexpected retained headers: %q", headers)
			}
		})
	}
}

func TestLedgerPricingFailurePreservesOutcomeAndUsage(t *testing.T) {
	f := newRoutingFixture(t)
	for _, status := range []string{"success", "error", "timeout"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			// Shadow only pricing on this connection. The real migrated tables
			// remain visible to the fixture through its separate connection.
			db, _ := testdb.Open(t)
			db.SetMaxOpenConns(1)
			if _, err := db.Exec(`SELECT set_config('search_path', current_schema() || ',public', false);
				CREATE SEQUENCE price_attempt;
				CREATE FUNCTION logos_price_recorded_usage(integer,integer,integer,timestamptz,text,text)
				RETURNS bigint LANGUAGE plpgsql AS $$
				BEGIN
					IF nextval('price_attempt') = 1 THEN
						RAISE EXCEPTION 'fixture pricing failure';
					END IF;
					RETURN (SELECT sum(token_count) FROM usage_tokens WHERE log_entry_id = $1);
				END $$`); err != nil {
				t.Fatal(err)
			}
			store := ledger{db: db}
			req := httptest.NewRequest("POST", "/v1/completions", nil)
			req.Header.Set("Logos-Logging", "FULL")
			rec, err := store.begin(ctx, f.key, req, nil, "", time.Now(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.routed(ctx, rec, int64(f.model), int64(f.provider), true, false); err != nil {
				t.Fatal(err)
			}
			out := observation{counts: billingcounts.Counts{"completion_tokens": 11}, response: json.RawMessage(`{"content":"delivered"}`)}
			if err := store.settle(ctx, rec, out, status, ""); err == nil || !strings.Contains(err.Error(), "fixture pricing failure") {
				t.Fatalf("expected a retryable snapshot error, got %v", err)
			}
			check := func(tokens int, wantCost sql.NullInt64) {
				t.Helper()
				var gotStatus, content string
				var total int
				var done bool
				var cost sql.NullInt64
				if err := f.db.QueryRow(`SELECT coalesce(result_status::text,'pending'), coalesce(response_payload->>'content',''),
					coalesce((SELECT sum(token_count) FROM usage_tokens WHERE log_entry_id=l.id),0),
					cost_finalized, settled_cost_micro_cents FROM log_entry l WHERE id=$1`, rec.id).
					Scan(&gotStatus, &content, &total, &done, &cost); err != nil {
					t.Fatal(err)
				}
				if gotStatus != status || content != "delivered" || total != tokens || done != wantCost.Valid || cost != wantCost {
					t.Fatalf("status=%s response=%q tokens=%d finalized=%t cost=%v", gotStatus, content, total, done, cost)
				}
			}
			check(11, sql.NullInt64{})
			retry := func(result string) {
				t.Helper()
				replay := observation{counts: billingcounts.Counts{"completion_tokens": 99}}
				if err := store.settle(ctx, rec, replay, result, ""); err != nil {
					t.Fatal(err)
				}
			}
			if status == "success" {
				retry("error")
				check(11, sql.NullInt64{})
			}
			retry(status)
			check(11, sql.NullInt64{Int64: 11, Valid: true})
			f.exec("UPDATE usage_tokens SET token_count=12 WHERE log_entry_id=$1", rec.id)
			retry(status)
			check(12, sql.NullInt64{Int64: 12, Valid: true})
			if status == "success" {
				f.exec("UPDATE log_entry SET cache_hit=true, settled_cost_micro_cents=0 WHERE id=$1", rec.id)
				retry(status)
				check(12, sql.NullInt64{Int64: 0, Valid: true})
			}
		})
	}
}

func TestAuditJSONNormalizesOnlyDecodedNULs(t *testing.T) {
	raw := json.RawMessage(`{"a\u0000":"literal \\u0000, surrogate \ud800, counted12","n":1234567890123456789,"b":"\u0000value"}`)
	got := auditJSON(raw)
	const want = `{"a":"literal \\u0000, surrogate �, counted12","n":1234567890123456789,"b":"value"}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestDisconnectedStreamRetriesContendedUsageWithoutDoubleBilling(t *testing.T) {
	f := newRoutingFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	store := ledger{db: f.db}
	rec, err := store.begin(ctx, f.key, httptest.NewRequest("POST", "/v1/chat/completions", nil), nil, "", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.routed(ctx, rec, int64(f.model), int64(f.provider), true, false); err != nil {
		t.Fatal(err)
	}

	// A competing writer still holds a partial quantity for this request.
	// Keep the lock timeout on the only other connection in this fixture.
	f.db.SetMaxOpenConns(2)
	writer, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `INSERT INTO usage_tokens(log_entry_id,type_id,token_count)
  VALUES($1,(SELECT id FROM token_types WHERE name='billed_output_characters'),1)`, rec.id); err != nil {
		t.Fatal(err)
	}
	f.exec("SET lock_timeout = '200ms'")
	out := observation{counts: billingcounts.Counts{
		"billed_requests": 1, "billed_output_characters": 5, "usage_estimated": 1,
		"prompt_tokens": 4, "completion_tokens": 2, "total_tokens": 6,
	}}
	const message = "Client disconnected"
	err = store.settle(ctx, rec, out, "error", message)
	var lock *pq.Error
	if !errors.As(err, &lock) || lock.Code != "55P03" {
		t.Fatalf("expected PostgreSQL usage lock timeout, got %v", err)
	}
	var pending bool
	err = f.db.QueryRowContext(ctx, `SELECT result_status IS NULL AND timestamp_response IS NULL
  AND error_message IS NULL AND NOT cost_finalized AND settled_cost_micro_cents IS NULL
  AND NOT EXISTS(SELECT FROM usage_tokens WHERE log_entry_id=l.id)
  FROM log_entry l WHERE id=$1`, rec.id).Scan(&pending)
	if err != nil || !pending {
		t.Fatalf("incomplete billing became visible before retry: pending=%v, error=%v", pending, err)
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := store.settle(ctx, rec, out, "error", message); err != nil {
		t.Fatal(err)
	}
	// A late duplicate must neither overwrite the delivered quantities nor add a second billable request.
	late := observation{counts: billingcounts.Counts{"billed_requests": 1, "billed_output_characters": 1}}
	if err := store.settle(ctx, rec, late, "error", "late"); err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(out.counts)
	if err != nil {
		t.Fatal(err)
	}
	var settled bool
	err = f.db.QueryRowContext(ctx, `SELECT l.result_status='error' AND l.timestamp_response IS NOT NULL AND l.error_message=$2
  AND l.cost_finalized AND l.settled_cost_micro_cents IS NULL AND count(*)=$3
  AND jsonb_object_agg(tt.name,u.token_count)=$4::jsonb
  FROM log_entry l JOIN usage_tokens u ON u.log_entry_id=l.id JOIN token_types tt ON tt.id=u.type_id
  WHERE l.id=$1 GROUP BY l.id`, rec.id, message, len(out.counts), string(want)).Scan(&settled)
	if err != nil || !settled {
		t.Fatalf("expected one finalized local request with the original usage: settled=%v, error=%v", settled, err)
	}
}
