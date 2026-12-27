package inference

import (
	"database/sql"
	"net/http/httptest"
	"testing"
	"time"

	"logos.local/orchestrator/protocols"
)

func TestLedgerServiceTierAndReportedUsage(t *testing.T) {
	f := newRoutingFixture(t)
	store := ledger{db: f.db}
	const counts = `"prompt_tokens":1000,"completion_tokens":300,"total_tokens":1300`
	for _, tc := range []struct {
		name, tier, usage, want string
	}{
		{"canonical", `"priority"`, counts, "priority"},
		{"flex", `"Flex"`, counts, "flex"},
		{"absent", "", counts, ""},
		{"case and whitespace", `" Priority "`, counts, "priority"},
		{"blank", `"   "`, counts, ""},
		{"invalid type", `{"value":"priority"}`, counts, ""},
		{"null", `null`, counts, ""},
		{"unrepresentable tier", `"prio\u0000rity"`, counts, ""},
		{"unrepresentable quantity", `"priority"`, counts + `,"prompt\u0000_tokens":9000`, "priority"},
		{"unrepresentable detail", `"priority"`, counts + `,"prompt_tokens_details":{"cache\u0000d_tokens":900}`, "priority"},
	} {
		for _, path := range []string{"v1/chat/completions", protocols.Responses} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				ctx := t.Context()
				req := httptest.NewRequest("POST", "/"+path, nil)
				req.Header.Set("Logos-Logging", "FULL")
				rec, err := store.begin(ctx, f.key, req, nil, "", time.Now(), 0)
				if err != nil {
					t.Fatal(err)
				}
				if err := store.routed(ctx, rec, int64(f.model), int64(f.provider), true, false); err != nil {
					t.Fatal(err)
				}
				body := `{"service_tier":` + tc.tier + `,"usage":{` + tc.usage + `}}`
				if tc.tier == "" {
					body = `{"usage":{` + tc.usage + `}}`
				}
				if path == protocols.Responses {
					body = `{"type":"response.completed","response":` + body + `}`
				}
				trace := tracking{path: path, full: true}
				if err := trace.event([]byte(body)); err != nil {
					t.Fatal(err)
				}
				if err := store.settle(ctx, rec, trace.observation, "success", ""); err != nil {
					t.Fatal(err)
				}
				var tier sql.NullString
				var cost sql.NullInt64
				var total, entries int
				err = f.db.QueryRow(`SELECT service_tier,settled_cost_micro_cents,
      (SELECT count(*) FROM usage_tokens WHERE log_entry_id=l.id),
      (SELECT u.token_count FROM usage_tokens u JOIN token_types tt ON tt.id=u.type_id WHERE u.log_entry_id=l.id AND tt.name='total_tokens')
      FROM log_entry l WHERE id=$1 AND result_status='success' AND cost_finalized`, rec.id).Scan(&tier, &cost, &entries, &total)
				if err != nil {
					t.Fatal(err)
				}
				if tier.Valid != (tc.want != "") || tier.String != tc.want || cost.Valid || entries != 3 || total != 1300 {
					t.Fatalf("tier=%v cost=%v entries=%d total=%d", tier, cost, entries, total)
				}
			})
		}
	}
}

func TestResponseStreamRetainsEarlyTierWithoutChargingProvisionalTokens(t *testing.T) {
	for _, tc := range []struct{ name, final, want string }{
		{"missing", ``, "flex"},
		{"malformed", `"service_tier":"de\u0000fault",`, "flex"},
		{"updated", `"service_tier":"Priority",`, "priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trace := tracking{path: protocols.Responses}
			if err := trace.event([]byte(`{"type":"response.created","response":{"service_tier":" Flex ","usage":{"input_tokens":999}}}`)); err != nil {
				t.Fatal(err)
			}
			if trace.settledUsage || len(trace.counts) != 0 {
				t.Fatal("provisional counts reported as actual usage")
			}
			if err := trace.event([]byte(`{"type":"response.completed","response":{` + tc.final + `"usage":{"input_tokens":10,"output_tokens":5}}}`)); err != nil {
				t.Fatal(err)
			}
			if trace.tier != tc.want || trace.counts["total_tokens"] != 15 || !trace.settledUsage {
				t.Fatalf("tier=%q, tokens=%v", trace.tier, trace.counts)
			}
		})
	}
}
