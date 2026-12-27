package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"logos.local/gateway/credentials"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBatchCloudURLsAndCredentials(t *testing.T) {
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "")
	p := batchProvider{id: 1, kind: "azure", base: "https://resource.example/openai/deployments/chat", secret: "fixture"}
	url, err := p.requestURL("batches", "batch-1", "cancel", "")
	if err != nil || url != "https://resource.example/openai/v1/batches/batch-1/cancel" {
		t.Fatalf("URL = %q, %v", url, err)
	}
	t.Setenv("LOGOS_AZURE_BATCH_API_VERSION", "2024-10-21")
	url, err = p.requestURL("files", "", "", "limit=1")
	if err != nil || url != "https://resource.example/openai/files?api-version=2024-10-21&limit=1" {
		t.Fatalf("dated URL = %q %v", url, err)
	}
	for _, id := range []string{"../secret", "%2e%2e", "..", "foreign?key=x", "id#frag"} {
		if _, err = p.requestURL("files", id, "content", ""); err == nil {
			t.Fatalf("accepted unsafe id %q", id)
		}
	}
	for _, host := range []string{"http://provider.example", "https://provider.example", "http://127.0.0.1:1234"} {
		r, _ := http.NewRequest("GET", host, nil)
		err := p.authorize(r)
		if host == "http://provider.example" {
			if err == nil {
				t.Fatal("unsafe credential transport")
			}
		} else if err != nil || r.Header.Get("api-key") != "fixture" {
			t.Fatal("missing Azure provider credential")
		}
	}
}
func TestBatchInputRejectsReferencesAndAuthorizesTools(t *testing.T) {
	input := []byte(`{"custom_id":"1","url":"/v1/responses","body":{"model":"Text","tools":[{"type":"image_generation","model":"Image"}]}}`)
	names, err := inspectBatchLines(input, nil)
	if err != nil || strings.Join(names, ",") != "image,text" {
		t.Fatalf("requested models = %v, %v", names, err)
	}
	catalog := map[string]batchModel{"text": {name: "Text", azureName: "batch-deploy"}}
	if err = permitBatch(names, catalog); err == nil {
		t.Fatal("missing image model grant accepted")
	}
	rewritten, err := rewriteBatch(input, catalog, true)
	if err != nil || !strings.Contains(string(rewritten), `"model":"batch-deploy"`) || !strings.Contains(string(rewritten), `"url":"/responses"`) {
		t.Fatalf("Azure rewrite %s, %v", rewritten, err)
	}
	for _, raw := range []string{string(input) + "\n" + string(input), strings.Replace(string(input), `"tools":`, `"previous_response_id":"provider-state","tools":`, 1)} {
		if _, err = inspectBatchLines([]byte(raw), nil); err == nil {
			t.Fatal("invalid input accepted")
		}
	}
}
func TestBatchMetadataReadsLeaveNoRequestLogEntry(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		audited      bool
	}{
		{"GET", "/v1/batches", false},
		{"GET", "/v1/files", false},
		{"GET", "/v1/batches/batch-1", false},
		{"GET", "/jobs/v1/files/file-1", false},
		{"GET", "/v1/files/file-1/content", true},
		{"POST", "/v1/files", true},
		{"POST", "/v1/batches", true},
		{"POST", "/v1/batches/batch-1/cancel", true},
		{"DELETE", "/v1/files/file-1", true},
	} {
		op, err := parseBatchRoute(tc.path, tc.method)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		if got := auditedBatchCall(tc.method, op); got != tc.audited {
			t.Errorf("%s %s audited = %v, want %v", tc.method, tc.path, got, tc.audited)
		}
	}
}
func TestProviderBatchPostgres(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_GATEWAY_TEST_DSN to run the provider batch integration")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	var allowed bool
	if err := db.QueryRowContext(ctx, `SELECT current_database()='logos_gateway_test' AND EXISTS(SELECT 1 FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&allowed); err != nil || !allowed {
		t.Fatalf("test database guard: %v", err)
	}
	var mu sync.Mutex
	file := ""
	var stallMedia string
	headersSent := make(chan struct{}, 1)
	refuseCreation := false
	calls := map[string]int{}
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		route := r.Method + " " + r.URL.Path
		calls[route]++
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer synthetic-batch-secret" {
			w.WriteHeader(401)
			return
		}
		switch route {
		case "GET /v1/batches":
			fmt.Fprint(w, `{"object":"list","data":[]}`)
		case "POST /v1/files":
			part, _, err := r.FormFile("file")
			if err != nil {
				w.WriteHeader(400)
				return
			}
			data, _ := io.ReadAll(part)
			part.Close()
			file = string(data)
			fmt.Fprint(w, `{"object":"file","id":"file-ci-provider"}`)
		case "GET /v1/files/file-ci-provider/content":
			fmt.Fprint(w, file)
		case "POST /v1/chat/completions":
			if stallMedia != "" {
				w.Header().Set("Content-Type", stallMedia)
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				headersSent <- struct{}{}
				select {
				case <-r.Context().Done():
				case <-time.After(8 * time.Second):
				}
				return
			}
			fmt.Fprint(w, `{"id":"native-queue-response","object":"chat.completion","model":"ci-model","choices":[{"message":{"role":"assistant","content":"executed in Go"}}],"usage":{"prompt_tokens":1000,"completion_tokens":300}}`)
		case "POST /v1/batches":
			if refuseCreation {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"error":{"message":"Batch not supported for ci-model"}}`)
				return
			}
			fmt.Fprint(w, `{"object":"batch","id":"batch-ci-provider","input_file_id":"file-ci-provider","status":"validating"}`)
		case "GET /v1/batches/batch-ci-provider":
			fmt.Fprint(w, `{"object":"batch","id":"batch-ci-provider","input_file_id":"file-ci-provider","output_file_id":"file-result","status":"completed","request_counts":{"total":1,"completed":1,"failed":0}}`)
		case "GET /v1/files/file-result/content":
			fmt.Fprintln(w, `{"custom_id":"sample","response":{"status_code":200,"body":{"model":"ci-model-2026","choices":[{"message":{"content":"Hallo"}}],"usage":{"prompt_tokens":1000,"completion_tokens":300}}}}`)
		case "GET /v1/files/file-result", "DELETE /v1/files/file-result":
			fmt.Fprint(w, `{"id":"file-result","object":"file"}`)
		case "POST /v1/batches/batch-ci-provider/cancel":
			fmt.Fprint(w, `{"id":"batch-ci-provider","status":"cancelling"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	id := 16301
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// An explicit budget: the schema default is 0, which admission enforces
	// as "exhausted" and would reject every request with HTTP 402.
	exec(`INSERT INTO teams(id,name,default_cloud_rpm_limit,default_cloud_tpm_limit,default_monthly_budget_micro_cents) VALUES ($1,'gateway-batch-integration',NULL,NULL,100000000)`, id)
	defer func() {
		for _, q := range []string{"DELETE FROM batch_objects WHERE provider_id=$1 OR api_key_id=$1", "DELETE FROM log_entry WHERE api_key_id=$1", "DELETE FROM token_prices WHERE provider_id=$1", "DELETE FROM team_model_permissions WHERE team_id=$1", "DELETE FROM team_provider_permissions WHERE team_id=$1", "DELETE FROM api_keys WHERE id=$1", "DELETE FROM model_provider WHERE provider_id=$1", "DELETE FROM providers WHERE id=$1", "DELETE FROM models WHERE id=$1", "DELETE FROM users WHERE id=$1", "DELETE FROM teams WHERE id=$1"} {
			if _, err := db.Exec(q, id); err != nil {
				t.Errorf("cleanup: %v", err)
			}
		}
	}()
	exec("INSERT INTO users(id,username,name,prename,email,role) VALUES($1,'batch-ci','test','batch','batch-ci@example.test','app_admin')", id)
	exec("INSERT INTO api_keys(id,key_value,name,key_type,team_id,user_id,is_active,use_custom_permissions) VALUES($1,'lg-batch-ci','batch-ci','developer',$1,$1,true,false)", id)
	exec("INSERT INTO models(id,name) VALUES($1,'ci-model')", id)
	exec("INSERT INTO providers(id,name,base_url,provider_type,cloud_provider_type,privacy_level,auth_name,auth_format,api_key) VALUES($1,'ci-provider',$2,'cloud','openai','CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','synthetic-batch-secret')", id, provider.URL)
	exec("INSERT INTO model_provider(provider_id,model_id) VALUES($1,$1)", id)
	exec("INSERT INTO team_model_permissions(team_id,model_id) VALUES($1,$1)", id)
	exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
	exec(`INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
 SELECT type_id,$1,$1,unit,min_context_tokens,'batch',valid_from,price_per_k_unit/2 FROM token_prices WHERE model_id=501 AND provider_id=501`, id)
	g := Gateway{db: db, admission: newAdmission(db, ""), client: *provider.Client()}
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	k := gatewayKey{id: id, team: id, user: id, level: "BILLING"}
	policy := admissionPolicy{kind: "developer"}
	ask := func(key gatewayKey, method, path string, body []byte, media string, want int) string {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(string(body)))
		r.Header.Set("Content-Type", media)
		r.Header.Set("logos-logging", "NO")
		w := httptest.NewRecorder()
		if !g.serveBatch(w, r, key, policy, time.Now()) || w.Code != want {
			t.Fatalf("%s %s returned %d %s (want %d)", method, path, w.Code, w.Body.String(), want)
		}
		return w.Body.String()
	}
	upload := &batchUpload{filename: "fixture.jsonl", content: []byte(`{"custom_id":"sample","method":"POST","url":"/v1/chat/completions","body":{"model":"ci-model","messages":[]}}`)}
	buf, media, _ := batchMultipart(upload)
	ask(k, "POST", "/jobs/v1/files", buf, media, 200)
	foreign := k
	foreign.team++
	ask(foreign, "GET", "/openai/v1/files/file-ci-provider/content", nil, "", 404)
	ask(k, "GET", "/v1/files", nil, "", 200)
	create := []byte(`{"input_file_id":"file-ci-provider","endpoint":"/v1/chat/completions","completion_window":"24h"}`)
	// Ownership of the input file does not grant the submitting role or
	// restore a provider permission withdrawn since upload.
	exec("UPDATE users SET role='app_developer' WHERE id=$1", id)
	denied := ask(k, "POST", "/jobs/openai/batches", []byte("not JSON"), "application/json", 403)
	if !strings.Contains(denied, "batch_admin_required") {
		t.Fatal(denied)
	}
	exec("UPDATE users SET role='app_admin' WHERE id=$1", id)
	ask(foreign, "POST", "/v1/batches", create, "application/json", 404)
	exec("DELETE FROM team_provider_permissions WHERE team_id=$1", id)
	ask(k, "POST", "/v1/batches", create, "application/json", 403)
	exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
	exec("DELETE FROM team_model_permissions WHERE team_id=$1", id)
	ask(k, "POST", "/v1/batches", create, "application/json", 403)
	exec("INSERT INTO team_model_permissions(team_id,model_id) VALUES($1,$1)", id)
	ask(k, "POST", "/v1/batches", create, "application/json", 200)
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute), providers: map[int]bool{id: true}})
	ask(k, "POST", "/jobs/v1/files", buf, media, 402)
	ask(k, "POST", "/v1/batches", create, "application/json", 402)
	// Existing work stays cancellable after role and provider revocation.
	// Settlement keeps the creating request's opt-out if the key changes.
	exec("UPDATE users SET role='app_developer' WHERE id=$1", id)
	exec("UPDATE api_keys SET log='FULL' WHERE id=$1", id)
	exec("DELETE FROM team_provider_permissions WHERE team_id=$1", id)
	ask(foreign, "POST", "/v1/batches/batch-ci-provider/cancel", nil, "", 404)
	ask(k, "GET", "/v1/batches/batch-ci-provider", nil, "", 403)
	ask(k, "POST", "/v1/batches/batch-ci-provider/cancel", nil, "", 200)
	exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
	exec("UPDATE users SET role='app_admin' WHERE id=$1", id)
	// A client may never poll the batch. The background pass must still book it.
	if err := g.reconcileBatches(ctx); err != nil {
		t.Fatal(err)
	}
	var backgroundSettled bool
	if err := db.QueryRowContext(ctx, "SELECT settled_at IS NOT NULL FROM batch_objects WHERE kind='batch' AND upstream_id='batch-ci-provider'").Scan(&backgroundSettled); err != nil || !backgroundSettled {
		t.Fatalf("no-poll settlement = %v, %v", backgroundSettled, err)
	}
	answer := parseObject([]byte(ask(k, "GET", "/v1/batches/batch-ci-provider", nil, "", 200)))
	mapped := batchText(answer["output_file_id"])
	if mapped != batchResultID(id, "file-result") {
		t.Fatalf("bad mapping: %s", mapped)
	}
	mappedInfo := parseObject([]byte(ask(k, "GET", "/v1/files/"+mapped, nil, "", 200)))
	if batchText(mappedInfo["id"]) != mapped {
		t.Fatal("result exposed provider's ID")
	}
	ask(k, "GET", "/v1/files/"+mapped+"/content", nil, "", 200)
	ask(k, "GET", "/v1/batches/batch-ci-provider", nil, "", 200)
	controls := func() (n int) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM log_entry WHERE api_key_id=$1 AND request_id LIKE 'batch-api-%'", id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	written := controls()
	for _, path := range []string{"/v1/batches", "/v1/files", "/v1/batches/batch-ci-provider", "/v1/files/" + mapped} {
		ask(k, "GET", path, nil, "", 200)
	}
	if after := controls(); written == 0 || after != written {
		t.Fatalf("control entries went from %d to %d on metadata reads", written, after)
	}
	var cost int64
	var count, chars int
	err = db.QueryRowContext(ctx, `SELECT count(*),max(settled_cost_micro_cents),max((SELECT ut.token_count FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id WHERE log_entry_id=le.id AND tt.name='billed_output_characters'))
 FROM log_entry le WHERE api_key_id=$1 AND service_tier='batch' AND cost_finalized`, id).Scan(&count, &cost, &chars)
	if err != nil || count != 1 || cost != 28000 || chars != 5 {
		t.Fatalf("batch ledger count=%d cost=%d chars=%d err=%v", count, cost, chars, err)
	}
	var private bool
	err = db.QueryRowContext(ctx, `SELECT privacy_level='BILLING' AND input_payload IS NULL AND team_id=$1 AND user_id=$1
 FROM log_entry WHERE api_key_id=$1 AND service_tier='batch'`, id).Scan(&private)
	if err != nil || !private {
		t.Fatalf("settlement lost owner or logging opt-out: %t %v", private, err)
	}
	exec("UPDATE api_keys SET log='BILLING' WHERE id=$1", id)
	// A provider can reject a file even after its capability probe succeeded.
	// In auto mode the same request creates a real queue entry. Its execution
	// traverses the ordinary model selector and signed TLS provider call.
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	g.admission.keyStatement, err = db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.admission.keyStatement.Close()
	g.exactDeployments, err = db.Prepare(exactDeploymentQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.exactDeployments.Close()
	g.allDeployments, err = db.Prepare(allDeploymentsQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer g.allDeployments.Close()
	mu.Lock()
	refuseCreation = true
	mu.Unlock()
	local := parseObject([]byte(ask(k, "POST", "/v1/batches", create, "application/json", 200)))
	if batchText(local["logos_execution"]) != "logos" || batchText(local["status"]) != "validating" {
		t.Fatalf("provider refusal did not enqueue: %s", local["status"])
	}
	lease, err := g.claimQueue(ctx, 120)
	if err != nil || lease.publicID != batchText(local["id"]) {
		t.Fatalf("claim recovered batch %q, %v", lease.publicID, err)
	}
	if err := g.runQueue(ctx, lease, 120, make(chan struct{}, 1), g.executeQueuedInSlot); err != nil {
		t.Fatal(err)
	}
	result := parseObject([]byte(ask(k, "GET", "/v1/batches/"+lease.publicID, nil, "", 200)))
	localFile := batchText(result["output_file_id"])
	if batchText(result["status"]) != "completed" || localFile == "" {
		t.Fatalf("recovered queue status: %s", result["status"])
	}
	if out := ask(k, "GET", "/v1/files/"+localFile+"/content", nil, "", 200); !strings.Contains(out, "executed in Go") {
		t.Fatalf("queue output: %s", out)
	}
	var ineligible bool
	if err := db.QueryRowContext(ctx, "SELECT NOT eligible AND source='refusal' FROM provider_model_batch_eligibility WHERE provider_id=$1 AND model_id=$1", id).Scan(&ineligible); err != nil || !ineligible {
		t.Fatalf("missing capability update: %v", err)
	}
	exec("UPDATE provider_model_batch_eligibility SET checked_at=now()-interval '100 days' WHERE provider_id=$1", id)
	models, err := g.batchModels(ctx, k)
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range models {
		if model.provider == id && model.eligible.Valid {
			t.Fatal("expired provider refusal still controls routing")
		}
	}
	mu.Lock()
	sent := calls["POST /v1/chat/completions"]
	mu.Unlock()
	if sent != 1 {
		t.Fatalf("provider inference dispatches after refusal = %d", sent)
	}
	t.Run("cancel while waiting for HTTP capacity", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		created := objectOf([]byte(ask(k, "POST", "/v1/batches", create, "application/json", 200)))
		b, err := g.claimQueue(ctx, 120)
		if err != nil || b.publicID != textOf(created["id"]) {
			t.Fatal("claim", err)
		}
		g.maxInFlight = 1
		defer func() { g.maxInFlight = 0 }()
		if !g.tryAcquire() {
			t.Fatal("could not reserve fixture slot")
		}
		slots := make(chan struct{}, 1)
		done := make(chan error, 1)
		go func() { done <- g.runQueue(ctx, b, 120, slots, g.executeQueuedInSlot) }()
		for len(slots) == 0 {
			select {
			case err := <-done:
				t.Fatal("queue returned before capacity was released", err)
			case <-ctx.Done():
				t.Fatal("batch slot not reserved")
			case <-time.After(time.Millisecond):
			}
		}
		exec("UPDATE batch_objects SET cancel_requested=true,status='cancelling' WHERE id=$1", b.id)
		g.release()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		now := calls["POST /v1/chat/completions"]
		mu.Unlock()
		var cancelled bool
		err = db.QueryRowContext(ctx, `SELECT status='cancelled' AND completed_requests=0 AND failed_requests=0
			AND NOT EXISTS (SELECT FROM batch_line_results WHERE batch_object_id=$1)
			FROM batch_objects WHERE id=$1`, b.id).Scan(&cancelled)
		if now != sent || err != nil || !cancelled || len(slots) != 0 || g.inFlight.Load() != 0 {
			t.Fatalf("calls after cancellation=%d, cancelled=%v, error=%v, slots=%d/%d", now-sent, cancelled, err, len(slots), g.inFlight.Load())
		}
	})
	for _, tc := range []struct {
		name, media, status string
		expire              bool
	}{
		{"cancelled line reaches its execution limit", "application/json", "cancelled", false},
		{"batch window bounds an unsolicited stream", "text/event-stream", "expired", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			t.Setenv("LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", "1000")
			mu.Lock()
			stallMedia = tc.media
			mu.Unlock()
			defer func() { mu.Lock(); stallMedia = ""; mu.Unlock() }()
			g.drainTimeout = time.Minute
			created := objectOf([]byte(ask(k, "POST", "/v1/batches", create, "application/json", 200)))
			batchID := textOf(created["id"])
			if tc.expire {
				t.Setenv("LOGOS_GATEWAY_ASYNC_TIMEOUT_MS", "60000")
				exec("UPDATE batch_objects SET created_at=now()-interval '24 hours'+interval '1 second' WHERE upstream_id=$1", batchID)
			}
			b, err := g.claimQueue(ctx, 120)
			if err != nil || b.publicID != batchID {
				t.Fatal(b.publicID, err)
			}
			slots := make(chan struct{}, 1)
			done := make(chan error, 1)
			go func() { done <- g.runQueue(ctx, b, 120, slots, g.executeQueuedInSlot) }()
			select {
			case <-headersSent:
			case err := <-done:
				t.Fatalf("worker returned before response headers: %v", err)
			case <-ctx.Done():
				t.Fatal("provider did not send response headers")
			}
			if !tc.expire {
				exec("UPDATE batch_objects SET cancel_requested=true,status='cancelling' WHERE id=$1", b.id)
			}
			if err := <-done; err != nil {
				t.Fatalf("worker lost its checkpoint context: %v", err)
			}
			var status, message string
			var failed, responseStatus int
			var released, settled bool
			err = db.QueryRowContext(ctx, `SELECT b.status,b.failed_requests,b.runner_id IS NULL AND b.lease_expires_at IS NULL,
				b.settled_at IS NOT NULL,(r.row#>>'{response,status_code}')::int,r.row#>>'{error,message}'
				FROM batch_objects b JOIN batch_line_results r ON r.batch_object_id=b.id
				JOIN batch_objects f ON f.kind='file' AND f.upstream_id=b.output_file_id
				JOIN batch_file_contents c ON c.batch_object_id=f.id
				WHERE b.id=$1 AND r.custom_id='sample' AND convert_from(c.content,'UTF8')::jsonb=r.row`, b.id).
				Scan(&status, &failed, &released, &settled, &responseStatus, &message)
			if err != nil || status != tc.status || failed != 1 || !released || !settled || responseStatus != 504 || message != batchLineTimeoutMessage {
				t.Fatalf("batch=%s failed=%d released=%t settled=%t line=%d %q err=%v", status, failed, released, settled, responseStatus, message, err)
			}
			if len(slots) != 0 || g.inFlight.Load() != 0 {
				t.Fatal("timed-out line retained an inference slot")
			}
			var chargedAsError bool
			err = db.QueryRowContext(ctx, `SELECT result_status='error' AND cost_finalized AND error_message=$2 FROM log_entry
				WHERE api_key_id=$1 AND request_id LIKE 'gw-%' ORDER BY id DESC LIMIT 1`, k.id, batchLineTimeoutMessage).Scan(&chargedAsError)
			if err != nil || !chargedAsError {
				t.Fatalf("timeout was not settled as an error: %v", err)
			}
		})
	}
	t.Run("ownership failures", func(t *testing.T) { checkBatchOwnershipFailures(t, k, policy, upload) })
	t.Run("reconciliation window", func(t *testing.T) { checkBatchReconciliationWindow(t, k) })
	checkQueueFileLifecycle(t, &g, k, policy, upload.filename, buf, media, ask)
	exec("DELETE FROM team_provider_permissions WHERE team_id=$1", id)
	ask(k, "GET", "/v1/files/"+mapped+"/content", nil, "", 403)
	deleted := parseObject([]byte(ask(k, "DELETE", "/v1/files/"+mapped, nil, "", 200)))
	if batchText(deleted["id"]) != mapped {
		t.Fatal("deletion exposed the upstream file ID")
	}
	ask(k, "GET", "/v1/files/"+mapped, nil, "", 404)
	t.Setenv("LOGOS_INTERNAL_SECRET", "fixture-signing-secret")
	token := issueTestBatchCredential(t, &g, id)
	res, _, err := g.batchCredentialAuth(context.Background(), token)
	if err != nil || res.id != id {
		t.Fatalf("scoped token: %v", err)
	}
	t.Run("signed upload", func(t *testing.T) {
		exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
		defer exec("DELETE FROM team_provider_permissions WHERE team_id=$1", id)
		r := httptest.NewRequest("POST", "/jobs/openai/v1/files", strings.NewReader(string(buf)))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", media)
		r.Header.Set("X-Logos-Batch-Execution", "logos")
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, r)
		if rec.Code != 200 {
			t.Fatalf("signed upload returned HTTP %d", rec.Code)
		}
		fileID := batchText(parseObject(rec.Body.Bytes())["id"])
		owner, err := g.ownedBatch(ctx, k, "file", fileID)
		if err != nil || owner.execution != "logos" || owner.key != k.id || owner.team != k.team {
			t.Fatalf("incorrect upload ownership: %v", err)
		}
		content := ask(k, "GET", "/v1/files/"+fileID+"/content", nil, "", 200)
		if batchText(parseObject(parseObject([]byte(content))["body"])["model"]) != "ci-model" {
			t.Error("upload lost the requested model")
		}
		ask(k, "DELETE", "/v1/files/"+fileID, nil, "", 200)
	})
	t.Run("webservice batch submission", func(t *testing.T) {
		exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
		defer exec("DELETE FROM team_provider_permissions WHERE team_id=$1", id)
		checkWebserviceBatchSubmission(t, &g, k, buf, media)
	})
	exec("UPDATE api_keys SET is_active=false WHERE id=$1", id)
	if _, _, err := g.batchCredentialAuth(ctx, token); err != sql.ErrNoRows {
		t.Fatalf("revoked scoped key: %v", err)
	}
	if _, ok := credentials.VerifyBatch(token+"x", "fixture-signing-secret", time.Now()); ok {
		t.Fatal("tampered token accepted")
	}
	t.Run("direct images", func(t *testing.T) {
		exec("UPDATE api_keys SET is_active=true WHERE id=$1", id)
		exec("INSERT INTO team_provider_permissions(team_id,provider_id) VALUES($1,$1)", id)
		checkDirectImageBatches(t, &g, k, policy)
	})
}

func issueTestBatchCredential(t *testing.T, g *Gateway, keyID int) string {
	t.Helper()
	req := httptest.NewRequest("POST", "/internal/batch_credentials", strings.NewReader(fmt.Sprintf(`{"api_key_id":%d}`, keyID)))
	req.Header.Set("Authorization", "Bearer fixture-signing-secret")
	w := httptest.NewRecorder()
	g.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	return batchText(parseObject(w.Body.Bytes())["credential"])
}

// The webservice exchanges a credential for each call so a slow upload
// cannot consume the credential lifetime of the subsequent batch creation.
func checkWebserviceBatchSubmission(t *testing.T, g *Gateway, key gatewayKey, file []byte, media string) {
	t.Helper()
	submit := func(path, kind, contentType, body string) batchOwner {
		t.Helper()
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		r.Header.Set("logos_key", issueTestBatchCredential(t, g, key.id))
		if contentType != "" {
			r.Header.Set("X-Logos-Batch-Execution", "logos")
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("%s returned HTTP %d", path, w.Code)
		}
		id := batchText(parseObject(w.Body.Bytes())["id"])
		owner, err := g.ownedBatch(t.Context(), key, kind, id)
		if err != nil || owner.execution != "logos" || owner.key != key.id || owner.team != key.team || owner.user != key.user {
			t.Fatalf("incorrect %s ownership: %v", kind, err)
		}
		return owner
	}
	upload := submit("/v1/files", "file", media, string(file))
	input := fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h"}`, upload.upstream)
	job := submit("/v1/batches", "batch", "application/json", input)
	if job.inputFile != upload.upstream {
		t.Fatal("batch did not reference the signed upload")
	}

	cancelled := submit("/v1/batches/"+job.upstream+"/cancel", "batch", "", "")
	if cancelled.id != job.id || batchText(cancelled.data["status"]) != "cancelling" {
		t.Fatal("the queued batch was not cancelled")
	}
	finishQueueCancellation(t, g, job.upstream)
}
