package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestEffectiveLoggingHeader(t *testing.T) {
	for _, tc := range []struct{ defaultLevel, first, alt, want string }{
		{"FULL", "", "", "FULL"}, {"FULL", "garbage", "", "BILLING"}, {"BILLING", "YES", "", "FULL"},
		{"BILLING", "", "yes", "FULL"}, {"FULL", "no", "yes", "BILLING"}, {"BILLING", "  ", "yes", "BILLING"},
	} {
		h := http.Header{}
		if tc.first != "" {
			h.Set("logos-logging", tc.first)
		}
		if tc.alt != "" {
			h.Set("logos_logging", tc.alt)
		}
		if got := effectiveLogLevel(h, tc.defaultLevel); got != tc.want {
			t.Errorf("level %q %v = %q, want %q", tc.defaultLevel, h, got, tc.want)
		}
	}
}

func TestQuotaOverridesMatchNumericSettings(t *testing.T) {
	for _, tc := range []struct {
		json     string
		rpm, tpm int
	}{
		{`{"cloud_rpm_limit":0,"rpm_limit":4,"cloud_tpm_limit":null,"tpm_limit":7}`, 0, 7},
		{`{"rpm_limit":"21","cloud_tpm_limit":1.9,"local_only":true}`, 3, 1},
		{`{"rpm_limit":12.75,"tpm_limit":4294967297,"other":{"foo":7}}`, 12, 1},
		{`{"rpm_limit":-2.3,"tpm_limit":null}`, -2, 8},
		{`["historical"]`, 3, 8},
	} {
		r, p := resolveQuotas(tc.json, 3, 8)
		if r != tc.rpm || p != tc.tpm {
			t.Errorf("%s = %d, %d, want %d, %d", tc.json, r, p, tc.rpm, tc.tpm)
		}
	}
}

func TestProviderLeaseOutageAndStatus(t *testing.T) {
	a := newAdmission(nil, "")
	g := Gateway{admission: a}
	ctx := t.Context()
	failure := func(provider, status int) {
		t.Helper()
		f := a.checkProviderCap(ctx, provider)
		if (f == nil && status != 0) || (f != nil && f.status != status) {
			t.Fatalf("provider %d = %v, want %d", provider, f, status)
		}
	}
	failure(1, 503)
	a.caps.active.Store(&providerLease{expires: time.Now().Add(4 * time.Second), providers: map[int]bool{1: true}})
	failure(1, 503)
	failure(2, 0)
	t.Setenv("LOGOS_INTERNAL_SECRET", "testsecret")
	query := func(auth string) (int, string) {
		req := httptest.NewRequest("GET", "/internal/provider-spend/status", nil)
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		g.providerSpendStatus(w, req)
		return w.Code, w.Body.String()
	}
	if status, _ := query("Bearer testsecret"); status != 503 {
		t.Fatalf("incomplete lease status %d", status)
	}
	a.caps.blocked.Store(&providerLease{expires: time.Now().Add(4 * time.Second), providers: map[int]bool{1: true}})
	failure(1, 402)
	failure(2, 0)
	if status, _ := query(""); status != 401 {
		t.Fatal("missing auth")
	}
	if status, _ := query("Bearer wrong"); status != 401 {
		t.Fatal("wrong auth")
	}
	status, body := query("Bearer testsecret")
	var v struct {
		IDs []int `json:"blocked_provider_ids"`
		TTL int64 `json:"valid_for_ms"`
	}
	if status != 200 || json.Unmarshal([]byte(body), &v) != nil || len(v.IDs) != 1 || v.IDs[0] != 1 || v.TTL < 1 || v.TTL > 4000 {
		t.Fatalf("unexpected lease %d: %s", status, body)
	}
}

func TestDisabledBudgetCacheAlwaysReads(t *testing.T) {
	cache := budgetCache{entries: map[budgetKey]*budgetEntry{}, maxStale: time.Minute}
	calls := 0
	for range 3 {
		_, err := cache.get(t.Context(), budgetKey{}, func(context.Context) (budgetValue, error) { calls++; return budgetValue{}, nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 || len(cache.entries) != 0 {
		t.Errorf("calls %d, cached %d", calls, len(cache.entries))
	}
}

// Run against a disposable, Liquibase-migrated database named logos_gateway_test with
// benchmarks/gateway_concurrency/seed.sql and seed_budget.sql applied. The maintenance
// operations intentionally scan their partial indexes across the entire test database.
func TestAccountingPostgres(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_GATEWAY_TEST_DSN for the disposable ledger integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	var allowed bool
	err = db.QueryRowContext(ctx, `SELECT current_database()='logos_gateway_test' AND EXISTS
  (SELECT 1 FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&allowed)
	if err != nil || !allowed {
		t.Fatalf("expected isolated, seeded logos_gateway_test: %v", err)
	}
	a := newAdmission(db, "")
	g := Gateway{db: db, admission: a}
	a.keyStatement, err = db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer a.keyStatement.Close()
	k, p, err := a.auth(ctx, "lg-bench-gw-0000")
	if err != nil {
		t.Fatal(err)
	}
	d := deployment{provider: 501, model: 501}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("DELETE FROM provider_spend_policies WHERE provider_id=501")
	t.Cleanup(func() { _, _ = db.Exec("DELETE FROM provider_spend_policies WHERE provider_id=501") })
	refresh := func() {
		t.Helper()
		if err := a.refreshProviderCaps(ctx); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	var f *admissionFailure
	k.budget, f = a.check(ctx, k, p, d, 100)
	if f != nil {
		t.Fatal(f)
	}
	k.level = "FULL"
	k.input = []byte(`{"reasoning_effort":"high","input":"fixture"}`)
	k.reasoningEffort = "high"
	newRow := func() int {
		t.Helper()
		id, err := g.reserve(ctx, k, d, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec("DELETE FROM log_entry WHERE id=$1", id) })
		return id
	}
	id := newRow()
	at := time.Now()
	times := timing{call: at, first: at.Add(time.Millisecond), end: at.Add(2 * time.Millisecond)}
	c := capture{counts: usage{"prompt_tokens": 1000, "completion_tokens": 300, "integration_metric": 1, "huge": math.MaxInt32 + 1, "": 2, "no_usage": 0}, tier: "default", responseBody: []byte(`{"answer":"hello"}`)}
	if err := g.settle(id, times, c, ""); err != nil {
		t.Fatal(err)
	}
	if err := g.settle(id, times, c, "duplicate error callback"); err != nil {
		t.Fatal(err)
	}
	assertRow := func(id, cost int, status string, n int, expectPayload bool) {
		t.Helper()
		var realCost int
		var realStatus string
		var final, hasPayload bool
		var entries int
		err := db.QueryRowContext(ctx, `SELECT settled_cost_micro_cents,result_status,cost_finalized,
  response_payload IS NOT NULL,(SELECT count(*) FROM usage_tokens WHERE log_entry_id=le.id) FROM log_entry le WHERE id=$1`, id).Scan(&realCost, &realStatus, &final, &hasPayload, &entries)
		if err != nil || cost != realCost || status != realStatus || !final || entries != n || expectPayload != hasPayload {
			t.Fatalf("row %d: got %d %q finalized=%v payload=%v counts=%d err=%v", id, realCost, realStatus, final, hasPayload, entries, err)
		}
	}
	assertRow(id, 56000, "success", 3, true)
	var reason, label, tier string
	err = db.QueryRowContext(ctx, `SELECT reasoning_effort,input_payload->>'input',service_tier FROM log_entry WHERE id=$1`, id).Scan(&reason, &label, &tier)
	if err != nil || reason != "high" || label != "fixture" || tier != "default" {
		t.Fatalf("logged fields: %s %s %s %v", reason, label, tier, err)
	}
	exec("UPDATE log_entry SET cost_finalized=false,settled_cost_micro_cents=NULL WHERE id=$1", id)
	if err := a.finalizeUnsettled(ctx); err != nil {
		t.Fatal(err)
	}
	assertRow(id, 56000, "success", 3, true)
	k.level = "BILLING"
	failed := newRow()
	if err := g.settle(failed, times, c, "upstream error"); err != nil {
		t.Fatal(err)
	}
	assertRow(failed, 56000, "error", 3, false)
	missed := newRow()
	if err := g.settle(missed, times, capture{}, ""); err != nil {
		t.Fatal(err)
	}
	assertRow(missed, 1000000, "success", 0, false)
	abandoned := newRow()
	exec("UPDATE log_entry SET timestamp_request=now()-interval '2 days' WHERE id=$1", abandoned)
	if err := a.reconcileStale(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.settle(abandoned, times, c, ""); err != nil {
		t.Fatal(err)
	}
	assertRow(abandoned, 0, "error", 0, false)
	exec(`INSERT INTO provider_spend_policies(provider_id,effective_month,limit_micro_cents) VALUES(501,date_trunc('month',CURRENT_DATE)::date,1)`)
	refresh()
	if f := a.checkProviderCap(ctx, 501); f == nil || f.status != 402 {
		t.Fatalf("expected provider cap: %v", f)
	}
	exec("UPDATE provider_spend_policies SET limit_micro_cents=NULL WHERE provider_id=501")
	refresh()
	if f := a.checkProviderCap(ctx, 501); f != nil {
		t.Fatalf("new unlimited policy: %v", f)
	}
	if err := a.recordRejection(k, d, &admissionFailure{429, "integration rate limit", nil}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec("DELETE FROM log_entry WHERE api_key_id=501 AND error_message='HTTP 429: integration rate limit'")
	})
	var denied bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM log_entry WHERE api_key_id=501 AND error_message='HTTP 429: integration rate limit' AND rate_limit_admitted=false AND settled_cost_micro_cents=0 AND cost_finalized AND input_payload IS NULL)").Scan(&denied)
	if err != nil || !denied {
		t.Fatalf("missing recorded rejection: %v", err)
	}
	a.config.reservation = 0
	if id, err := g.reserve(ctx, k, d, time.Now()); id != 0 || err != nil {
		t.Fatalf("zero reservation returned %d: %v", id, err)
	}
	if err := g.settle(0, times, c, ""); err != nil {
		t.Fatal(err)
	}
}
