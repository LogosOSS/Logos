package inference

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/identity"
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

func TestAuditJSONNormalizesOnlyDecodedNULs(t *testing.T) {
	raw := json.RawMessage(`{"a\u0000":"literal \\u0000, surrogate \ud800, counted12","n":1234567890123456789,"b":"\u0000value"}`)
	got := auditJSON(raw)
	const want = `{"a":"literal \\u0000, surrogate �, counted12","n":1234567890123456789,"b":"value"}`
	if got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
