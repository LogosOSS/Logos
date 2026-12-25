package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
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
	assertBilling := func(id int, wantCost int64, wantIssue string) {
		t.Helper()
		var cost, view int64
		var issue string
		err := db.QueryRowContext(ctx, `SELECT le.settled_cost_micro_cents,lc.cost_micro_cents,
             coalesce(le.classification_statistics #>> '{billing,issue}','') FROM log_entry le
             JOIN log_entry_cost lc ON lc.log_entry_id=le.id WHERE le.id=$1 AND le.cost_finalized`, id).Scan(&cost, &view, &issue)
		if err != nil || cost != wantCost || view != cost || issue != wantIssue {
			t.Fatalf("log %d: stored %d, view %d, issue %q, err %v", id, cost, view, issue, err)
		}
	}
	assertRow(id, 56000, "success", 3, true)
	t.Run("stream retains flex price after malformed tier", func(t *testing.T) {
		exec(`INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
 SELECT type_id,model_id,provider_id,unit,min_context_tokens,'flex',valid_from,price_per_k_unit/2
 FROM token_prices WHERE model_id=501 AND provider_id=501 AND service_tier='default'`)
		defer exec("DELETE FROM token_prices WHERE model_id=501 AND provider_id=501 AND service_tier='flex'")
		captured := capture{eventStream: true}
		timing := times
		g.observe(ctx, d, &captured, []byte(`{"type":"response.created","response":{"service_tier":" Flex "}}`), &timing, at)
		result := g.observe(ctx, d, &captured, []byte(`{"type":"response.completed","response":{"service_tier":"de\u0000fault","usage":{"input_tokens":1000,"output_tokens":300}}}`), &timing, at)
		var cost float64
		raw := objectOf(objectOf(objectOf(result)["response"])["usage"])["cost"]
		if err := json.Unmarshal(raw, &cost); err != nil || math.Round(cost*1e8) != 28000 || captured.tier != "flex" {
			t.Fatalf("tier=%q price=%f err=%v", captured.tier, cost, err)
		}
		row := newRow()
		if err := g.settle(row, timing, captured, ""); err != nil {
			t.Fatal(err)
		}
		assertRow(row, 28000, "success", 2, false)
	})
	t.Run("usage with invalid optional metadata", func(t *testing.T) {
		for _, tc := range []struct{ name, extra string }{
			{"tier", `"service_tier":"def\u0000ault","usage":{"prompt_tokens":1000,"completion_tokens":300}`},
			{"quantity", `"usage":{"prompt_tokens":1000,"completion_tokens":300,"prompt\u0000_tokens":9000}`},
			{"detail", `"usage":{"prompt_tokens":1000,"completion_tokens":300,"prompt_tokens_details":{"cache\u0000d_tokens":900}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte("{" + tc.extra + "}")
				captured := capture{}
				timing := times
				result := g.observe(ctx, d, &captured, raw, &timing, time.Now())
				row := newRow()
				if err := g.settle(row, timing, captured, ""); err != nil {
					t.Fatal(err)
				}
				assertRow(row, 56000, "success", 2, false)
				if captured.tier != "" || textOf(objectOf(objectOf(result)["usage"])["cost_currency"]) != "USD" {
					t.Fatal("invalid optional metadata suppressed the usage price or selected an unintended tier")
				}
			})
		}
	})

	t.Run("large responses without usage retain direct and batch fallback rules", func(t *testing.T) {
		body := strings.NewReader(`{"data":[{"embedding":[` + strings.Repeat("0,", jsonCaptureLimit/2) + `0]}]}`)
		large := capture{tokenOperation: true}
		if err := g.relayJSON(ctx, httptest.NewRecorder(), d, readUpstream(ctx, body), &large, &timing{}, true); err != nil {
			t.Fatal(err)
		}
		direct := newRow()
		if err := g.settle(direct, times, large, ""); err != nil {
			t.Fatal(err)
		}
		assertBilling(direct, defaultEstimateMicroCents, "fallback_missing_usage")

		batch, err := g.reserve(context.WithValue(ctx, batchPriorityKey{}, k.id), k, d, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.Exec("DELETE FROM log_entry WHERE id=$1", batch) })
		if err := g.settle(batch, times, large, ""); err != nil {
			t.Fatal(err)
		}
		var unpriced bool
		err = db.QueryRowContext(ctx, `SELECT cost_finalized AND settled_cost_micro_cents IS NULL
			AND classification_statistics #>> '{billing,issue}' = 'unknown_price'
			FROM log_entry WHERE id=$1`, batch).Scan(&unpriced)
		if err != nil || !unpriced {
			t.Fatalf("batch line without usage: unpriced=%v, error=%v", unpriced, err)
		}
	})
	t.Run("image tool settled once with both model prices", func(t *testing.T) {
		var toolModel int
		if err := db.QueryRowContext(ctx, "INSERT INTO models(name) VALUES($1) RETURNING id", queueID("test-image")).Scan(&toolModel); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = db.Exec("DELETE FROM token_prices WHERE model_id=$1", toolModel)
			_, _ = db.Exec("DELETE FROM models WHERE id=$1", toolModel)
		})
		exec("INSERT INTO model_provider(model_id,provider_id) VALUES ($1,501)", toolModel)
		exec("INSERT INTO model_aliases(model_id,alias) VALUES ($1,'synthetic-image-alias')", toolModel)
		t.Cleanup(func() {
			_, _ = db.Exec("DELETE FROM model_aliases WHERE model_id=$1", toolModel)
			_, _ = db.Exec("DELETE FROM model_provider WHERE model_id=$1", toolModel)
		})
		index, err := g.batchModelIndex(ctx, d.provider)
		if err != nil || index.image["synthetic-image-alias"] != toolModel {
			t.Fatalf("unresolved image alias: %v", err)
		}
		exec(`INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
		 SELECT id,$1,501,'image',0,'default','2020-01-01',500000 FROM token_types WHERE name='billed_output_images'`, toolModel)
		response := []byte(`{"usage":{"input_tokens":1000,"output_tokens":300},"output":[{"type":"image_generation_call","result":"A"},{"type":"image_generation_call","result":"B"}]}`)
		testDeployment := d
		testDeployment.images = &imageBilling{toolModel: toolModel}
		var captured capture
		priced := objectOf(g.observe(ctx, testDeployment, &captured, response, &timing{}, at))
		var cost float64
		if err := json.Unmarshal(objectOf(priced["usage"])["cost"], &cost); err != nil || math.Round(cost*1e8) != 57000 {
			t.Fatalf("observed image price: %f %v", cost, err)
		}
		logID := newRow()
		for range 2 {
			if err := g.settle(logID, times, captured, ""); err != nil {
				t.Fatal(err)
			}
		}
		assertImage := func(id int, expectedModel int) {
			t.Helper()
			var model sql.NullInt64
			var delivered int
			err := db.QueryRowContext(ctx, `SELECT classification_statistics #>> '{billing,image_tool,model_id}',
                 classification_statistics #>> '{billing,image_tool,quantities,billed_output_images}'
                 FROM log_entry WHERE id=$1`, id).Scan(&model, &delivered)
			if err != nil || delivered != 2 || model.Valid != (expectedModel != 0) || model.Int64 != int64(expectedModel) {
				t.Fatalf("image model %v, delivered %d, err %v", model, delivered, err)
			}
			if expectedModel != 0 {
				assertBilling(id, 57_000, "")
			} else {
				assertBilling(id, defaultEstimateMicroCents, "fallback_missing_price")
			}
		}
		assertImage(logID, toolModel)
		testDeployment.images.toolModel = 0
		priced = objectOf(g.observe(ctx, testDeployment, &captured, response, &timing{}, at))
		if objectOf(priced["usage"])["cost"] != nil {
			t.Fatal("unmapped tool received a partial chat price")
		}
		unknown := newRow()
		if err := g.settle(unknown, times, captured, ""); err != nil {
			t.Fatal(err)
		}
		assertImage(unknown, 0)
		direct := newRow()
		directCounts := usage{"image_generation_request": 1}
		if err := g.settle(direct, times, capture{counts: directCounts, image: &imageUsage{main: directCounts}}, ""); err != nil {
			t.Fatal(err)
		}
		assertBilling(direct, defaultEstimateMicroCents, "fallback_missing_usage")
		exec(`UPDATE log_entry SET cost_finalized=false,settled_cost_micro_cents=NULL,
                 classification_statistics=classification_statistics #- '{billing,issue}' WHERE id IN ($1,$2,$3)`, logID, unknown, direct)
		if err := a.finalizeUnsettled(ctx); err != nil {
			t.Fatal(err)
		}
		assertImage(logID, toolModel)
		assertImage(unknown, 0)
		assertBilling(direct, defaultEstimateMicroCents, "fallback_missing_usage")
		t.Run("failed Responses event preserves provider usage without a wire price", func(t *testing.T) {
			testDeployment.images.toolModel = toolModel
			for _, toolUsed := range []bool{false, true} {
				nested := objectOf(response)
				nested["error"] = json.RawMessage(`{"message":"provider failed after inference"}`)
				nested["status"] = json.RawMessage(`"failed"`)
				if !toolUsed {
					delete(nested, "output")
				}
				event, _ := json.Marshal(map[string]any{"type": "response.failed", "response": nested})
				stream := "event: response.failed\r\ndata: " + string(event) + "\r\n\r\n"
				rd := readUpstream(ctx, strings.NewReader(stream))
				writer := httptest.NewRecorder()
				dst := streamWriter{w: writer}
				cap := capture{image: &imageUsage{model: toolModel, tool: usage{}}}
				if err := g.stream(ctx, testDeployment, rd, &dst, &cap, &timing{}); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(writer.Body.String(), `"cost"`) || cap.providerError == "" || cap.counts["prompt_tokens"] != 1000 || cap.counts["completion_tokens"] != 300 {
					t.Fatalf("failure capture=%+v", cap)
				}
				failed := newRow()
				if err := g.settle(failed, times, cap, cap.providerError); err != nil {
					t.Fatal(err)
				}
				if toolUsed {
					assertImage(failed, toolModel)
				} else {
					assertRow(failed, 56000, "error", 2, false)
				}
			}
		})
		t.Run("large measured pixel count agrees with the client price", func(t *testing.T) {
			exec(`INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
			 SELECT id,$1,501,'pixel',0,'default','2020-01-01',1000 FROM token_types WHERE name='billed_output_pixels'`, toolModel)
			depl := d
			depl.model = toolModel
			depl.images = &imageBilling{direct: true}
			var captured capture
			resp := objectOf(g.observe(ctx, depl, &captured, []byte(`{"usage":{},"data":[{"b64_json":"A","size":"50000x50000"}]}`), &timing{}, at))
			var usd float64
			if err := json.Unmarshal(objectOf(resp["usage"])["cost"], &usd); err != nil || usd != 25 {
				t.Fatalf("measured image cost on the wire: %g %v", usd, err)
			}
			id := newRow()
			exec("UPDATE log_entry SET model_id=$1 WHERE id=$2", depl.model, id)
			if err := g.settle(id, times, captured, ""); err != nil {
				t.Fatal(err)
			}
			assertBilling(id, 2_500_000_000, "")
		})
		batch := batchUsageLine{Request: queueID("test-batch-image"), Model: d.model, Status: "success", Counts: captured.counts, ImageModel: toolModel, Tool: captured.image.tool}
		t.Cleanup(func() { _, _ = db.Exec("DELETE FROM log_entry WHERE request_id=$1", batch.Request) })
		for range 2 {
			if err := g.writeBatchUsage(ctx, batchOwner{provider: d.provider, key: k.id, team: k.team}, []batchUsageLine{batch}); err != nil {
				t.Fatal(err)
			}
		}
		var batchID int
		if err := db.QueryRowContext(ctx, "SELECT id FROM log_entry WHERE request_id=$1", batch.Request).Scan(&batchID); err != nil {
			t.Fatal(err)
		}
		assertImage(batchID, toolModel)
	})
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
	t.Run("adapted effort preserves submitted payload", func(t *testing.T) {
		retryID := newRow()
		if err := g.settle(retryID, times, capture{resentEffort: "low", counts: usage{"total_tokens": 0}}, ""); err != nil {
			t.Fatal(err)
		}
		var actual, submitted string
		if err := db.QueryRowContext(ctx, `SELECT reasoning_effort,input_payload->>'reasoning_effort' FROM log_entry WHERE id=$1`, retryID).Scan(&actual, &submitted); err != nil || actual != "low" || submitted != "high" {
			t.Fatalf("effective %q submitted %q: %v", actual, submitted, err)
		}
	})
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
	t.Run("disabled hold retains the log and books only successful estimates", func(t *testing.T) {
		a.config.reservation = 0
		t.Cleanup(func() { a.config.reservation = defaultEstimateMicroCents })
		for _, tc := range []struct {
			label   string
			capture capture
			failure string
			cost    int64
			issue   string
		}{
			{"missing usage", capture{}, "", defaultEstimateMicroCents, "fallback_missing_usage"},
			{"unpriced usage", capture{counts: usage{"integration_metric": 1}}, "", defaultEstimateMicroCents, "fallback_missing_price"},
			{"unpriced tool", capture{counts: c.counts, image: &imageUsage{tool: usage{"billed_output_images": 1}}}, "", defaultEstimateMicroCents, "fallback_missing_price"},
			{"empty direct image", capture{counts: usage{"image_generation_request": 1}, image: &imageUsage{}}, "", defaultEstimateMicroCents, "fallback_missing_usage"},
			{"reported zero", capture{nothing: true}, "", 0, ""},
			{"error", capture{}, "upstream unavailable", 0, ""},
			{"uncertain relayed transfer", capture{chargeUnknown: true}, "response interrupted", defaultEstimateMicroCents, "fallback_missing_usage"},
			{"unmeasured failure", capture{counts: usage{"prompt_tokens": 1000, "usage_estimated": 1}}, "upstream unavailable", 0, ""},
			{"priced usage", c, "", 56_000, ""},
			{"estimated tokens", capture{counts: usage{"prompt_tokens": 1000, "usage_estimated": 1}}, "", 20_000, "fallback_missing_usage"},
		} {
			t.Run(tc.label, func(t *testing.T) {
				id := newRow()
				var held sql.NullInt64
				if err := db.QueryRowContext(ctx, `SELECT settled_cost_micro_cents FROM log_entry WHERE id=$1`, id).Scan(&held); err != nil || held.Valid {
					t.Fatalf("expected a log without a hold, got %v, err %v", held, err)
				}
				exec(`UPDATE log_entry SET classification_statistics='{"retained":true}' WHERE id=$1`, id)
				if err := g.settle(id, times, tc.capture, tc.failure); err != nil {
					t.Fatal(err)
				}
				assertBilling(id, tc.cost, tc.issue)
				var retained bool
				if err := db.QueryRowContext(ctx, `SELECT classification_statistics->>'retained' FROM log_entry WHERE id=$1`, id).Scan(&retained); err != nil || !retained {
					t.Fatal("classification data lost at settlement", err)
				}
			})
		}
		id := newRow()
		exec("UPDATE log_entry SET timestamp_request=now()-interval '2 days' WHERE id=$1", id)
		if err := a.reconcileStale(ctx); err != nil {
			t.Fatal(err)
		}
		assertRow(id, 0, "error", 0, false)
	})
	t.Run("estimates use the actual hold then the current estimate setting", func(t *testing.T) {
		t.Cleanup(func() { a.config.reservation = defaultEstimateMicroCents })
		for _, held := range []int64{0, 12345} {
			a.config.reservation = held
			id := newRow()
			a.config.reservation = 78_900
			if err := g.settle(id, times, capture{}, ""); err != nil {
				t.Fatal(err)
			}
			want := held
			if want == 0 {
				want = a.config.reservation
			}
			assertBilling(id, want, "fallback_missing_usage")
		}
	})
	if err := g.settle(0, times, c, ""); err != nil {
		t.Fatal(err)
	}
}
