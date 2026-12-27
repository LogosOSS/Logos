package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestBatchOutputMetersReportedWork(t *testing.T) {
	input := map[string]batchRequestUsage{"ok": {Model: "model-large"}, "bad": {Model: "model"}}
	models := batchModels{primary: map[string]int{"model": 10, "model-large": 11}}
	line := []byte(`{"custom_id":"ok","response":{"status_code":200,"body":{"model":"model-large-preview","output":[{"type":"message","content":[{"text":"🙌é"},{"content":["!" ]}]},{"type":"web_search_call","action":{"queries":["a","b"]}},{"type":"web_search"}],"pages":[{},{}],"usage":{"input_tokens":18,"output_tokens":4,"contentPolicyUnits":2,"wordPolicyUnits":0,"topicPolicyUnits":-1}}}}`)
	r, ok := batchOutputLine(line, 7, 93, models, input)
	if !ok || r.Request != "batch-93-ok" || r.Model != 11 || r.Status != "success" {
		t.Fatalf("billable output identity: %+v", r)
	}
	for name, want := range (usage{"prompt_tokens": 18, "completion_tokens": 4, "billed_requests": 1, "billed_output_characters": 3, "billed_search_queries": 3, "billed_search_prompts": 1, "billed_ocr_pages": 2, "billed_guardrail_contentPolicyUnits": 2}) {
		if r.Counts[name] != want {
			t.Errorf("%s = %d, want %d", name, r.Counts[name], want)
		}
	}
	for _, name := range []string{"billed_guardrail_wordPolicyUnits", "billed_guardrail_topicPolicyUnits"} {
		if _, present := r.Counts[name]; present {
			t.Errorf("included unconsumed guardrail %s", name)
		}
	}
	failed, ok := batchOutputLine([]byte(`{"custom_id":"bad","error":{"message":"provider refused input"},"response":{"status_code":400}}`), 8, 93, models, input)
	if !ok || failed.Model != 10 || failed.Status != "error" || !strings.Contains(failed.Error, "refused input") {
		t.Fatalf("error-file row: %+v", failed)
	}
	unnamed, ok := batchOutputLine([]byte(`{"response":{"status_code":429}}`), 19, 93, models, input)
	if !ok || unnamed.Request != "batch-93-line-19" || unnamed.Status != "error" {
		t.Fatal(unnamed)
	}
	if _, ok := batchOutputLine([]byte("unparseable"), 1, 93, models, input); ok {
		t.Fatal("malformed output row accepted")
	}
}

func TestBatchSettlementRetriesUnreadableOutputOnce(t *testing.T) {
	g := Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	var available atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/files/input/content":
			fmt.Fprintln(w, `{"custom_id":"refused","body":{"model":"bench-cloud-model"}}`)
		case "/v1/files/result/content":
			if !available.Load() {
				http.Error(w, "retry later", 503)
				return
			}
			fmt.Fprintln(w)
			fmt.Fprintln(w, "malformed")
			for i := 0; i < 500; i++ {
				fmt.Fprintf(w, "{\"custom_id\":\"item-%d\",\"response\":{\"status_code\":200,\"body\":{\"model\":\"bench-cloud-model\",\"usage\":{\"input_tokens\":3}}}}\n", i)
			}
			for range 2 {
				fmt.Fprintln(w, `{"custom_id":"refused","error":{"message":"bad input"},"response":{"status_code":400}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	g.client = *srv.Client()
	p := batchProvider{id: 501, base: srv.URL}
	b := batchOwner{kind: "batch", upstream: queueID("batch-meter"), key: 501, team: 501, user: 501, provider: 501, inputFile: "input", level: "BILLING"}
	if err := g.registerMinted(ctx, b, "failed"); err != nil {
		t.Fatal(err)
	}
	b, err := g.ownedBatch(ctx, gatewayKey{id: 501, team: 501, user: 501}, "batch", b.upstream)
	if err != nil {
		t.Fatal(err)
	}
	prefix := fmt.Sprintf("batch-%d-%%", b.id)
	t.Cleanup(func() {
		if _, err := g.db.Exec("DELETE FROM log_entry WHERE request_id LIKE $1", prefix); err != nil {
			t.Error(err)
		}
	})
	payload := parseObject([]byte(`{"status":"failed","error_file_id":"result"}`))
	if err := g.settleBatch(ctx, p, b, payload); err == nil {
		t.Fatal("output failure stamped as settled")
	}
	var released bool
	if err := g.db.QueryRowContext(ctx, "SELECT settled_at IS NULL AND settlement_lease_expires_at IS NULL FROM batch_objects WHERE id=$1", b.id).Scan(&released); err != nil || !released {
		t.Fatalf("retry lease = %v, %v", released, err)
	}
	available.Store(true)
	for range 2 {
		if err := g.settleBatch(ctx, p, b, payload); err != nil {
			t.Fatal(err)
		}
	}
	var total, success, failed, models int
	err = g.db.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE result_status='success'),count(*) FILTER(WHERE result_status='error'),count(*) FILTER(WHERE model_id=501)
	 FROM log_entry WHERE request_id LIKE $1 AND cost_finalized AND service_tier='batch'`, prefix).Scan(&total, &success, &failed, &models)
	if err != nil || total != 501 || success != 500 || failed != 1 || models != 501 {
		t.Fatalf("chunked retry produced %d rows, %d successful, %d failed, %d with model: %v", total, success, failed, models, err)
	}
}

func TestLegacyTextSettlementSurvivesDeletedInput(t *testing.T) {
	g := Gateway{db: queueTestDatabase(t)}
	ctx := t.Context()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/files/output/content" {
			fmt.Fprintln(w, `{"custom_id":"text","response":{"status_code":200,"body":{"model":"bench-cloud-model","usage":{"input_tokens":3}}}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	g.client = *srv.Client()
	b := batchOwner{kind: "batch", upstream: queueID("legacy"), key: 501, team: 501, provider: 501, inputFile: "deleted"}
	if err := g.registerMinted(ctx, b, "completed"); err != nil {
		t.Fatal(err)
	}
	if err := g.db.QueryRowContext(ctx, "SELECT id FROM batch_objects WHERE upstream_id=$1", b.upstream).Scan(&b.id); err != nil {
		t.Fatal(err)
	}
	rid := fmt.Sprintf("batch-%d-text", b.id)
	t.Cleanup(func() {
		if _, err := g.db.Exec("DELETE FROM log_entry WHERE request_id=$1", rid); err != nil {
			t.Error(err)
		}
	})
	if err := g.settleBatch(ctx, batchProvider{id: 501, base: srv.URL}, b, parseObject([]byte(`{"output_file_id":"output"}`))); err != nil {
		t.Fatal(err)
	}
	var model int
	if err := g.db.QueryRowContext(ctx, "SELECT model_id FROM log_entry WHERE request_id=$1 AND cost_finalized", rid).Scan(&model); err != nil || model != 501 {
		t.Fatalf("legacy output model=%d, err=%v", model, err)
	}
}

func TestBatchUploadEmptyFilename(t *testing.T) {
	const file = `name="file"; filename=""`
	const named = `name="file"; filename="job.jsonl"`
	const line = `{"custom_id":"one","method":"POST","url":"/v1/responses","body":{"model":"demo"}}`
	for _, tc := range []struct {
		name  string
		parts []string
		want  int
	}{
		{"unnamed file", []string{file}, 200},
		{"omitted filename", []string{`name="file"`}, 400},
		{"wrong field", []string{`name="other"; filename=""`}, 400},
		{"unnamed then named", []string{file, named}, 400},
		{"named then unnamed", []string{named, file}, 400},
		{"extra file in another field", []string{named, `name="other"; filename=""`}, 400},
		{"unnamed file over limit", []string{file}, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == 413 {
				t.Setenv("LOGOS_MAX_BATCH_FILE_BYTES", "32")
			}
			var body bytes.Buffer
			body.WriteString("--form\r\nContent-Disposition: form-data; name=purpose\r\n\r\nbatch\r\n")
			for _, part := range tc.parts {
				fmt.Fprintf(&body, "--form\r\nContent-Disposition: form-data; %s\r\nContent-Type: application/jsonl\r\n\r\n%s\r\n", part, line)
			}
			body.WriteString("--form--\r\n")
			u, err := readUpload(body.Bytes(), "multipart/form-data; boundary=form")
			if tc.want != 200 {
				if f, ok := err.(*batchError); !ok || f.status != tc.want {
					t.Fatalf("got %v, want HTTP %d", err, tc.want)
				}
				return
			}
			if err != nil || u.filename != "batch.jsonl" || u.media != "application/jsonl" || string(u.content) != line {
				t.Fatalf("unnamed file was not preserved: %v", err)
			}
		})
	}
}

func TestBatchUploadLimitsAndPurpose(t *testing.T) {
	upload := &batchUpload{filename: "input.jsonl", metadata: `{"group":"import"}`, content: []byte(strings.Repeat("x", 200))}
	raw, media, err := batchMultipart(upload)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := readUpload(raw, media)
	if err != nil || parsed.filename != upload.filename || !json.Valid([]byte(parsed.metadata)) {
		t.Fatalf("metadata: %+v %v", parsed, err)
	}
	for _, tc := range []struct {
		name, setting, value, media string
		raw                         []byte
		status                      int
	}{
		{"file", "LOGOS_MAX_BATCH_FILE_BYTES", "128", media, raw, 413},
		{"envelope", "LOGOS_MAX_BATCH_REQUEST_BYTES", "128", media, raw, 413},
		{"missing file", "", "", media, []byte{}, 400},
		{"truncated file", "", "", media, raw[:bytes.Index(raw, upload.content)+12], 400},
		{"truncated form field", "", "", media, raw[:bytes.Index(raw, []byte(upload.metadata))+4], 400},
		{"wrong format", "", "", "application/json", raw, 415},
		{"invalid purpose", "", "", media, []byte(strings.Replace(string(raw), "\r\n\r\nbatch\r\n", "\r\n\r\nother\r\n", 1)), 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setting != "" {
				t.Setenv(tc.setting, tc.value)
			}
			_, e := readUpload(tc.raw, tc.media)
			if f, ok := e.(*batchError); !ok || f.status != tc.status {
				t.Fatalf("returned %v, want HTTP %d", e, tc.status)
			}
		})
	}
}

func checkQueueFileLifecycle(t *testing.T, g *Gateway, k gatewayKey, policy admissionPolicy, filename string,
	buf []byte, media string, ask func(gatewayKey, string, string, []byte, string, int) string) {
	t.Helper()
	ctx := t.Context()
	uploadKey := k
	uploadKey.level = "FULL"
	req := httptest.NewRequest("POST", "/v1/files", bytes.NewReader(buf))
	req.Header.Set("Content-Type", media)
	req.Header.Set("X-Logos-Batch-Execution", "logos")
	res := httptest.NewRecorder()
	if !g.serveBatch(res, req, uploadKey, policy, time.Now()) || res.Code != 200 {
		t.Fatalf("queue upload returned %d: %s", res.Code, res.Body.String())
	}
	file := batchText(parseObject(res.Body.Bytes())["id"])
	if file == "" {
		t.Fatal("queue file ID missing")
	}
	var uploadSummary bool
	err := g.db.QueryRowContext(ctx, `SELECT privacy_level='FULL' AND input_payload->>'execution'='logos'
 AND input_payload->>'requests'='1' AND input_payload->'model_ids'=jsonb_build_array((SELECT id FROM models WHERE name='ci-model'))
 AND NOT (input_payload::text LIKE '%messages%')
 FROM log_entry WHERE api_key_id=$1 AND request_id LIKE 'batch-api-%' ORDER BY id DESC LIMIT 1`, k.id).Scan(&uploadSummary)
	if err != nil || !uploadSummary {
		t.Errorf("missing or unsafe upload summary: %v %v", uploadSummary, err)
	}
	path := "/v1/files/" + file
	details := parseObject([]byte(ask(k, "GET", path, nil, "", 200)))
	if batchText(details["filename"]) != filename || batchText(details["logos_execution"]) != "logos" {
		t.Fatalf("file metadata: %s", details)
	}
	for _, job := range []string{
		`{"endpoint":"/v1/no-such-endpoint","completion_window":"24h"}`,
		`{"endpoint":"/v1/chat/completions","completion_window":"1h"}`,
		`{"endpoint":"/v1/responses","completion_window":"24h"}`,
	} {
		input := []byte(strings.Replace(job, "{", fmt.Sprintf(`{"input_file_id":%q,`, file), 1))
		ask(k, "POST", "/v1/batches", input, "application/json", 400)
	}
	input := []byte(fmt.Sprintf(`{"input_file_id":%q,"endpoint":"/v1/chat/completions","completion_window":"24h","metadata":{"source":"sdk"}}`, file))
	create := httptest.NewRequest("POST", "/v1/batches", bytes.NewReader(input))
	create.Header.Set("Logos-Logging", "YES")
	response := httptest.NewRecorder()
	if !g.serveBatch(response, create, uploadKey, policy, time.Now()) || response.Code != 200 {
		t.Fatalf("create local batch: %d %s", response.Code, response.Body.String())
	}
	batch := parseObject(response.Body.Bytes())
	var created bool
	err = g.db.QueryRowContext(ctx, `SELECT b.log_level='FULL' AND le.privacy_level='FULL' AND le.input_payload->>'input_file_id'=b.input_file_id
 FROM batch_objects b JOIN log_entry le ON le.api_key_id=b.api_key_id
 WHERE b.kind='batch' AND b.upstream_id=$1 AND le.request_id LIKE 'batch-api-%' ORDER BY le.id DESC LIMIT 1`, batchText(batch["id"])).Scan(&created)
	if err != nil || !created {
		t.Errorf("creation log and batch consent differ: %t %v", created, err)
	}
	batchPath := "/v1/batches/" + batchText(batch["id"])
	if batchText(parseObject(batch["metadata"])["source"]) != "sdk" {
		t.Fatalf("batch lost caller metadata: %s", batch)
	}
	ask(k, "DELETE", path, nil, "", 409)
	cancelled := parseObject([]byte(ask(k, "POST", batchPath+"/cancel", nil, "", 200)))
	if batchText(cancelled["status"]) != "cancelling" {
		t.Fatalf("cancel status: %s", cancelled)
	}
	finishQueueCancellation(t, g, batchText(batch["id"]))
	final := parseObject([]byte(ask(k, "GET", batchPath, nil, "", 200)))
	if batchText(final["status"]) != "cancelled" || string(final["cancelled_at"]) == "null" {
		t.Fatalf("cancelled batch: %s", final)
	}
	ask(k, "DELETE", path, nil, "", 200)
	ask(k, "GET", path+"/content", nil, "", 404)
}

func TestBatchUploadSummaryCountsRequestsWithoutKeepingPrompts(t *testing.T) {
	content := []byte(`{"custom_id":"a","url":"/v1/responses","body":{"model":"Text","input":"private prompt","tools":[{"type":"image_generation","model":"Image"}]}}

{"custom_id":"b","url":"/v1/responses","body":{"model":"text","input":"private prompt"}}`)
	catalog := map[string]batchModel{"text": {id: 7, name: "Text"}, "image": {id: 8, name: "Image"}}
	for _, level := range []string{"FULL", "BILLING"} {
		audit := &batchAudit{}
		names, err := audit.inspectUpload(content, level)
		if err != nil || len(names) != 2 {
			t.Fatal(names, err)
		}
		upload := &batchUpload{filename: "fixture.jsonl", content: content, models: names}
		audit.upload(upload, 1, catalog)
		if level == "BILLING" {
			if audit.summary != nil || audit.directModels != nil {
				t.Fatal("billing-only request retained upload metadata")
			}
			continue
		}
		got := parseObject(audit.summary)
		if string(got["requests"]) != "2" || string(got["model_ids"]) != "[7]" || string(got["models"]) != `["Image","Text"]` || batchText(got["execution"]) != "provider" || strings.Contains(string(audit.summary), "private prompt") {
			t.Fatalf("unexpected upload summary: %s", audit.summary)
		}
	}
}

func finishQueueCancellation(t *testing.T, g *Gateway, batchID string) {
	t.Helper()
	ctx := t.Context()
	cancelLease, err := g.claimQueue(ctx, 120)
	if err != nil || cancelLease.publicID != batchID {
		t.Fatalf("acquiring cancellation: %v", err)
	}
	if err := g.runQueue(ctx, cancelLease, 120, make(chan struct{}, 1), g.executeQueuedInSlot); err != nil {
		t.Fatal(err)
	}
}
