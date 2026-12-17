package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestManagedBatchCloudBilling(t *testing.T) {
	db := queueTestDatabase(t)
	exec := func(t *testing.T, query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	const hold = 807000
	var providerID, imageID int
	imageData := strings.Repeat("A", jsonCaptureLimit+4)
	imageResponse := `{"data":[{"b64_json":"` + imageData + `"}],"usage":{"input_tokens":3,"output_tokens":5,"output_tokens_details":{"image_tokens":5}}}`
	held := make(chan sql.NullInt64, 1)
	var inputAvailable atomic.Bool
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch r.URL.Path {
			case "/openai/v1/files/input/content":
				if !inputAvailable.Load() {
					http.Error(w, "try later", http.StatusServiceUnavailable)
					return
				}
				fmt.Fprintln(w, `{"custom_id":"img","method":"POST","url":"/images/generations","body":{"model":"fixture-image-batch","size":"64x32","prompt":"a lighthouse"}}`)
			case "/openai/v1/files/output/content":
				fmt.Fprintln(w, `{"custom_id":"img","response":{"status_code":200,"body":`+imageResponse+`}}`)
			default:
				http.NotFound(w, r)
			}
			return
		}
		var balance sql.NullInt64
		if err := db.QueryRow(`SELECT settled_cost_micro_cents FROM log_entry WHERE provider_id=$1 AND result_status IS NULL`, providerID).Scan(&balance); err != nil {
			t.Error(err)
		}
		held <- balance
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/images/generations" {
			io.WriteString(w, imageResponse)
			return
		}
		var request struct{ Input string }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		switch request.Input {
		case "search":
			io.WriteString(w, `{"output":[{"type":"web_search_call"}],"usage":{"input_tokens":0,"output_tokens":0}}`)
		case "missing":
			io.WriteString(w, `{"status":"completed","output":[]}`)
		case "zero":
			io.WriteString(w, `{"status":"completed","usage":{"input_tokens":0,"output_tokens":0}}`)
		case "partial":
			io.WriteString(w, `{"status":"completed","usage":{"input_tokens":0}}`)
		case "image":
			io.WriteString(w, `{"status":"completed","usage":{"input_tokens":7,"output_tokens":2},"output":[{"type":"image_generation_call","result":"AA=="}]}`)
		case "failed":
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"message":"invalid"}}`)
		default:
			io.WriteString(w, `{"status":"completed","usage":{"input_tokens":7,"output_tokens":2}}`)
		}
	}))
	t.Cleanup(provider.Close)
	if err := db.QueryRow(`INSERT INTO providers(name,base_url,provider_type,cloud_provider_type,privacy_level,auth_name,auth_format,api_key)
		VALUES($1,$2,'cloud','openai','CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','fixture-cloud-key') RETURNING id`,
		queueID("managed-batch-billing"), provider.URL).Scan(&providerID); err != nil {
		t.Fatal(err)
	}
	var policyID int
	if err := db.QueryRow(`INSERT INTO policies(name,team_id,threshold_privacy,threshold_cost) VALUES($1,501,'CLOUD_NOT_IN_EU_BY_US_PROVIDER',-1024) RETURNING id`, queueID("test-policy")).Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exec(t, "DELETE FROM policies WHERE id=$1", policyID) })
	imageName := queueID("test-image-model")
	if err := db.QueryRow(`INSERT INTO models(name) VALUES($1) RETURNING id`, imageName).Scan(&imageID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		exec(t, "DELETE FROM log_entry WHERE provider_id=$1", providerID)
		exec(t, "DELETE FROM token_prices WHERE provider_id=$1", providerID)
		exec(t, "DELETE FROM providers WHERE id=$1", providerID)
		exec(t, "DELETE FROM models WHERE id=$1", imageID)
	})
	exec(t, "INSERT INTO model_provider(model_id,provider_id) VALUES(501,$1),($2,$1)", providerID, imageID)
	exec(t, "INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,$1)", providerID)
	exec(t, "INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,$1)", imageID)

	g := Gateway{db: db, admission: newAdmission(db, ""), client: *provider.Client(), maxInFlight: 1}
	g.admission.config.reservation = hold
	prepare := func(query string) *sql.Stmt {
		t.Helper()
		stmt, err := db.Prepare(query)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stmt.Close() })
		return stmt
	}
	g.admission.keyStatement = prepare(quotaQuery)
	g.exactDeployments = prepare(exactDeploymentQuery)
	g.allDeployments = prepare(allDeploymentsQuery)
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	known := func(n int64) sql.NullInt64 { return sql.NullInt64{Int64: n, Valid: true} }
	type expected struct {
		cost  sql.NullInt64
		issue string
	}
	checked := map[int]expected{}
	assertLedger := func(t *testing.T, id int, want expected) {
		t.Helper()
		var cost, visible sql.NullInt64
		var issue string
		if err := db.QueryRow(`SELECT le.settled_cost_micro_cents,lc.cost_micro_cents,coalesce(le.classification_statistics #>> '{billing,issue}','')
			FROM log_entry le JOIN log_entry_cost lc ON lc.log_entry_id=le.id WHERE le.id=$1 AND le.cost_finalized`, id).Scan(&cost, &visible, &issue); err != nil {
			t.Fatal(err)
		}
		if cost != want.cost || visible != want.cost || issue != want.issue {
			t.Fatalf("log %d settled=%v, visible=%v, issue=%q; want %+v", id, cost, visible, issue, want)
		}
	}
	run := func(t *testing.T, input, mode string, want expected) int {
		t.Helper()
		ctx := t.Context()
		if mode == "job" {
			ctx = context.WithValue(ctx, cloudJobKey{}, true)
		}
		tools := ""
		if input == "image" {
			tools = fmt.Sprintf(`,"tools":[{"type":"image_generation","model":%q}]`, imageName)
		}
		body := []byte(fmt.Sprintf(`{"model":"bench-cloud-model","input":%q%s}`, input, tools))
		headers := http.Header{"X-Logos-Provider": {strconv.Itoa(providerID)}}
		var status int
		var out []byte
		if mode == "direct" {
			r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", bytes.NewReader(body))
			r.Header = headers
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Policy", strconv.Itoa(policyID))
			r.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
			w := httptest.NewRecorder()
			g.ServeHTTP(w, r)
			status, out = w.Code, w.Body.Bytes()
		} else {
			status, out, _ = g.executeQueued(ctx, 501, "/v1/responses", headers, body)
		}
		isBatch := mode == "batch"
		wantHTTP := http.StatusOK
		if input == "failed" {
			wantHTTP = http.StatusBadRequest
		}
		if status != wantHTTP {
			t.Fatalf("HTTP %d: %s", status, out)
		}
		if input == "zero" {
			var price float64
			if err := json.Unmarshal(objectOf(objectOf(out)["usage"])["cost"], &price); err != nil || price != float64(want.cost.Int64)/1e8 {
				t.Fatalf("wire cost %g, expected %v, err=%v", price, want.cost, err)
			}
		}
		if curr := <-held; curr.Valid == isBatch || !isBatch && curr.Int64 != hold {
			t.Fatalf("in-flight hold=%v, mode=%s", curr, mode)
		}
		var id int
		var batched bool
		if err := db.QueryRow(`SELECT id,request_id LIKE 'gw-batch-%' FROM log_entry WHERE provider_id=$1 ORDER BY id DESC LIMIT 1`, providerID).Scan(&id, &batched); err != nil || batched != isBatch {
			t.Fatalf("log id=%d, batched=%v, mode=%s, err=%v", id, batched, mode, err)
		}
		assertLedger(t, id, want)
		checked[id] = want
		if input == "image" {
			var model, images, tokenCount int
			if err := db.QueryRow(`SELECT (classification_statistics #>> '{billing,image_tool,model_id}')::integer,
				(classification_statistics #>> '{billing,image_tool,quantities,billed_output_images}')::integer,
				(SELECT token_count FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id WHERE ut.log_entry_id=le.id AND tt.name='prompt_tokens')
				FROM log_entry le WHERE le.id=$1`, id).Scan(&model, &images, &tokenCount); err != nil || model != imageID || images != 1 || tokenCount != 7 {
				t.Fatalf("tool model=%d, delivered=%d, main tokens=%d, err=%v", model, images, tokenCount, err)
			}
		}
		return id
	}
	unpriced := expected{issue: "unknown_price"}
	for _, input := range []string{"measured", "missing", "partial", "image", "search"} {
		t.Run("unpriced/"+input, func(t *testing.T) { run(t, input, "batch", unpriced) })
	}
	t.Run("provider measured zero", func(t *testing.T) { run(t, "zero", "batch", expected{cost: known(0)}) })
	t.Run("failed", func(t *testing.T) { run(t, "failed", "batch", expected{cost: known(0)}) })
	t.Run("regular async job", func(t *testing.T) {
		run(t, "measured", "job", expected{cost: known(hold), issue: "fallback_missing_price"})
	})
	t.Run("regular async job with measured zero", func(t *testing.T) {
		run(t, "zero", "job", expected{cost: known(0)})
	})
	t.Run("direct policy route with measured zero", func(t *testing.T) {
		run(t, "zero", "direct", expected{cost: known(0)})
	})
	t.Run("repeat finalization after interruption", func(t *testing.T) {
		exec(t, `UPDATE log_entry SET cost_finalized=false,settled_cost_micro_cents=NULL,classification_statistics=classification_statistics #- '{billing,issue}'
			WHERE provider_id=$1 AND result_status='success'`, providerID)
		for range 2 {
			if err := g.admission.finalizeUnsettled(t.Context()); err != nil {
				t.Fatal(err)
			}
			for id, want := range checked {
				assertLedger(t, id, want)
			}
		}
	})
	t.Run("zero tariff on measured work", func(t *testing.T) {
		exec(t, `INSERT INTO token_prices(type_id,model_id,provider_id,unit,valid_from,price_per_k_unit)
			SELECT id,501,$1,'token','2025-01-01',0 FROM token_types WHERE name IN ('billed_input_uncached','billed_output_text')`, providerID)
		run(t, "measured", "batch", expected{cost: known(0)})
	})
	t.Run("request tariff also applies with zero tokens", func(t *testing.T) {
		exec(t, `INSERT INTO token_prices(type_id,model_id,provider_id,unit,valid_from,price_per_k_unit)
			SELECT id,501,$1,'request','2025-01-01',6000 FROM token_types WHERE name='billed_requests'`, providerID)
		id := run(t, "zero", "batch", expected{cost: known(6)})
		run(t, "zero", "job", expected{cost: known(6)})
		run(t, "zero", "direct", expected{cost: known(6)})
		exec(t, "UPDATE log_entry SET cost_finalized=false,settled_cost_micro_cents=NULL WHERE id=$1", id)
		if err := g.admission.finalizeUnsettled(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertLedger(t, id, checked[id])
	})
	t.Run("abandoned batch", func(t *testing.T) {
		ctx := context.WithValue(t.Context(), batchPriorityKey{}, 501)
		k := gatewayKey{id: 501, team: 501, level: "BILLING"}
		id, err := g.reserve(ctx, k, deployment{model: 501, provider: providerID}, time.Now().Add(-24*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if err = g.admission.reconcileStale(ctx); err != nil {
			t.Fatal(err)
		}
		var status string
		if err = db.QueryRow("SELECT result_status FROM log_entry WHERE id=$1", id).Scan(&status); err != nil || status != "error" {
			t.Fatalf("status=%s, err=%v", status, err)
		}
		assertLedger(t, id, expected{cost: known(0)})
	})
	t.Run("direct image uses the tariff of its execution mode", func(t *testing.T) {
		exec(t, `INSERT INTO token_types(name) VALUES('billed_output_image_tokens') ON CONFLICT(name) DO NOTHING`)
		exec(t, `INSERT INTO token_prices(type_id,model_id,provider_id,unit,service_tier,valid_from,price_per_k_unit)
			SELECT id,$1,$2,'token',tier,'2025-01-01',CASE name WHEN 'billed_input_uncached' THEN 0 ELSE rate END
			FROM token_types CROSS JOIN (VALUES ('default',100000),('batch',50000)) rates(tier,rate)
			WHERE name IN ('billed_input_uncached','billed_output_image_tokens')`, imageID, providerID)
		ctx := t.Context()
		body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"a lighthouse","size":"64x32"}`, imageName))
		status, out, _ := g.executeQueued(ctx, 501, "/v1/images/generations", nil, body)
		if status != 200 || !bytes.Contains(out, []byte(imageData)) {
			t.Fatalf("managed image returned HTTP %d and %d bytes", status, len(out))
		}
		if hold := <-held; hold.Valid {
			t.Fatalf("managed image held %v", hold)
		}
		var localID int
		if err := db.QueryRow(`SELECT id FROM log_entry WHERE provider_id=$1 AND model_id=$2 AND request_id LIKE 'gw-batch-%'`, providerID, imageID).Scan(&localID); err != nil {
			t.Fatal(err)
		}
		assertLedger(t, localID, expected{cost: known(500)})

		exec(t, `INSERT INTO provider_model_batch_eligibility(model_id,provider_id,eligible,batch_deployment)
			VALUES ($1,$2,true,'fixture-image-batch')`, imageID, providerID)
		t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "")
		t.Setenv("LOGOS_MAX_BATCH_FILE_BYTES", "1024")
		p := batchProvider{id: providerID, kind: "azure", base: provider.URL, secret: "fixture-cloud-key"}
		owner := batchOwner{id: providerID, provider: providerID, key: 501, team: 501, inputFile: "input"}
		if err := g.readBatchOutput(ctx, p, owner, nil, "output"); err == nil {
			t.Fatal("settlement must retry if the image input file is unavailable")
		}
		inputAvailable.Store(true)
		file := batchOwner{upstream: "input"}
		catalog := []batchModel{{id: imageID, provider: providerID, name: imageName, azureName: "fixture-image-batch"}}
		if err := verifyBatchInput(ctx, &g, p, &file, catalog, "images/generations"); err != nil {
			t.Fatal(err)
		}
		inputAvailable.Store(false)
		owner.kind, owner.upstream, owner.billing = "batch", queueID("image-batch"), file.billing
		if err := g.registerMinted(ctx, owner, "completed"); err != nil {
			t.Fatal(err)
		}
		var snapshot string
		if err := db.QueryRow("SELECT id, request_metadata::text FROM batch_objects WHERE upstream_id=$1", owner.upstream).Scan(&owner.id, &snapshot); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { exec(t, "DELETE FROM batch_objects WHERE id=$1", owner.id) })
		if strings.Contains(snapshot, "lighthouse") || !strings.Contains(snapshot, "64x32") {
			t.Fatal("expected only pricing metadata")
		}
		owner.billing = nil // a later process settles from the durable snapshot
		for range 2 {
			if err := g.settleBatch(ctx, p, owner, parseObject([]byte(`{"output_file_id":"output"}`))); err != nil {
				t.Fatal(err)
			}
		}
		var cleared bool
		if err := db.QueryRow("SELECT settled_at IS NOT NULL AND request_metadata IS NULL FROM batch_objects WHERE id=$1", owner.id).Scan(&cleared); err != nil || !cleared {
			t.Fatalf("settled snapshot cleared=%v, err=%v", cleared, err)
		}
		var importedID int
		if err := db.QueryRow(`SELECT min(id) FROM log_entry WHERE provider_id=$1 AND model_id=$2 AND service_tier='batch'
			HAVING count(*)=1`, providerID, imageID).Scan(&importedID); err != nil {
			t.Fatal(err)
		}
		assertLedger(t, importedID, expected{cost: known(250)})
		for _, id := range []int{localID, importedID} {
			var pixels int
			if err := db.QueryRow(`SELECT token_count FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
				WHERE ut.log_entry_id=$1 AND tt.name='billed_output_pixels'`, id).Scan(&pixels); err != nil || pixels != 2048 {
				t.Fatalf("log %d: delivered pixels=%d, err=%v", id, pixels, err)
			}
		}
	})
}
