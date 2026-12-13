package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJobMultipartFileHistory(t *testing.T) {
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	_ = form.WriteField("model", "speech")
	file, _ := form.CreateFormFile("file", "sample.wav")
	_, _ = io.WriteString(file, "file bytes outside the job history")
	_ = form.Close()
	snapshot, err := jobSnapshot(form.FormDataContentType(), buf.Bytes(), nil)
	raw, _ := json.Marshal(snapshot)
	if err != nil || !bytes.Contains(raw, []byte("sample.wav")) || bytes.Contains(raw, []byte("file bytes")) {
		t.Fatalf("job snapshot: %s %v", raw, err)
	}
}

func TestCloudJobWithOnlyOneSlot(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires dedicated gateway database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var isolated bool
	if err = db.QueryRowContext(ctx, `SELECT current_database()='logos_gateway_test' AND EXISTS(SELECT 1 FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&isolated); err != nil || !isolated {
		t.Fatal("dedicated gateway database required")
	}
	var calls atomic.Int64
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/chat/completions" || bodyStream(parseObject(b)) || r.Header.Get("Authorization") != "Bearer fixture-cloud-key" {
			t.Errorf("provider request: %s stream=%s", r.URL.Path, parseObject(b)["stream"])
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"async response"}}],"usage":{"prompt_tokens":7,"completion_tokens":3}}`)
	}))
	defer provider.Close()
	var pid int
	if err = db.QueryRow(`INSERT INTO providers(name,base_url,provider_type,cloud_provider_type,privacy_level,auth_name,auth_format,api_key)
 VALUES($1,$2,'cloud','openai','CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','fixture-cloud-key') RETURNING id`, queueID("job-test"), provider.URL).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	defer func() {
		for _, s := range []string{"DELETE FROM log_entry WHERE provider_id=$1", "DELETE FROM team_provider_permissions WHERE provider_id=$1", "DELETE FROM model_provider WHERE provider_id=$1", "DELETE FROM providers WHERE id=$1"} {
			_, _ = db.Exec(s, pid)
		}
	}()
	for _, s := range []string{"INSERT INTO model_provider(model_id,provider_id) VALUES(501,$1)", "INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,$1)"} {
		if _, err = db.Exec(s, pid); err != nil {
			t.Fatal(err)
		}
	}
	g := Gateway{db: db, admission: newAdmission(db, ""), client: *provider.Client(), maxInFlight: 1}
	prepare := func(sqlText string) *sql.Stmt {
		t.Helper()
		stmt, err := db.Prepare(sqlText)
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
	t.Setenv("LOGOS_GATEWAY_PUBLIC_ORIGIN", "https://logos.example")
	if err := g.startJobs(ctx); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "https://logos.example/jobs/openai/chat/completions", strings.NewReader(`{"model":"bench-cloud-model","messages":[{"role":"user","content":"async"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
	req.Host = "client-supplied.example"
	req.Header.Set("X-Forwarded-Host", "untrusted.example")
	req.Header.Set("X-Logos-Provider", strconv.Itoa(pid))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	id := string(parseObject(rec.Body.Bytes())["job_id"])
	defer db.Exec("DELETE FROM jobs WHERE id=$1", id)
	location := rec.Header().Get("Location")
	if location != "/jobs/"+id || batchText(parseObject(rec.Body.Bytes())["status_url"]) != "https://logos.example/jobs/"+id {
		t.Fatalf("Location %q", location)
	}
	for deadline := time.Now().Add(5 * time.Second); ; {
		req = httptest.NewRequest("GET", location, nil)
		req.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
		rec = httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		if rec.Code == 200 && batchText(parseObject(rec.Body.Bytes())["status"]) == "success" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("poll: %d %s", rec.Code, rec.Body.String())
		}
		time.Sleep(15 * time.Millisecond)
	}
	if calls.Load() != 1 || g.localRequests.Load() != 0 || !strings.Contains(rec.Body.String(), "async response") {
		t.Fatalf("cloud calls %d, poll %s", calls.Load(), rec.Body.String())
	}
	var safe bool
	err = db.QueryRow(`SELECT request_payload->'headers'->>'Authorization'='[REDACTED]' FROM jobs WHERE id=$1`, id).Scan(&safe)
	if err != nil || !safe {
		t.Fatal("persisted authorization header")
	}
	rec = httptest.NewRecorder()
	n, _ := strconv.Atoi(id)
	g.jobStatus(rec, req, gatewayKey{id: 502, team: 501}, n)
	if rec.Code != 403 {
		t.Fatal("another key could get the job")
	}
}

func TestJobPublicOriginRequiresAnOrigin(t *testing.T) {
	for _, raw := range []string{"file:///tmp/status", "https://invalid.example/service", "https://user@example.com", "https://example.com?mode=test", "https://example.com#link", "https://%"} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("LOGOS_GATEWAY_PUBLIC_ORIGIN", raw)
			g := new(Gateway)
			if err := g.startJobs(t.Context()); err == nil {
				t.Fatalf("accepted %q", raw)
			}
		})
	}
}

func TestJobErrorPreservesProviderDetails(t *testing.T) {
	for _, tt := range []struct{ raw, fallback, message string }{
		{`{"error":{"message":"not enough context","type":"invalid_request_error","code":"context_length_exceeded"}}`, "fallback", "not enough context"},
		{`{"detail":"Unavailable"}`, "fallback", "Unavailable"},
		{`{}`, "Interrupted by a restart", "Interrupted by a restart"},
	} {
		_, detail := jobError(400, []byte(tt.raw), tt.fallback)
		b, err := json.Marshal(detail)
		if err != nil {
			t.Fatal(err)
		}
		nested := parseObject(parseObject(b)["error"])
		if message := batchText(nested["message"]); message != tt.message {
			t.Fatalf("message %q, want %q", message, tt.message)
		}
	}
}

func TestJobStatusReflectsContextLengthErrors(t *testing.T) {
	code, _ := jobError(500, []byte(`{"error":{"message":"maximum context length exceeded"}}`), "")
	if code != 400 {
		t.Fatalf("expected HTTP 400, got %d", code)
	}
}

func TestPollHistoricalJobs(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires dedicated gateway database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var guard bool
	if err = db.QueryRow(`SELECT current_database()='logos_gateway_test' AND EXISTS(SELECT 1 FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&guard); err != nil || !guard {
		t.Fatal("dedicated job fixture required")
	}
	g := Gateway{db: db}
	owner := gatewayKey{id: 501, team: 501}
	cases := []struct {
		status, result, errMessage string
		code                       int
		expected                   string
	}{
		{"pending", "", "", 200, `"result":null`},
		{"success", `{"status_code":200,"data":{"encoding":"base64","content_type":"audio/wav","content_base64":"AAE="}}`, "", 200, `"content_base64":"AAE="`},
		{"success", `{"status_code":500,"data":{"error":{"message":"maximum context length exceeded"}}}`, "", 400, "context_length_exceeded"},
		{"success", `{"status_code":429,"data":{"detail":"Too many requests"}}`, "", 429, "rate_limit_error"},
		{"failed", "", "Interrupted by restart", 500, "Interrupted by restart"},
	}
	for _, tc := range cases {
		t.Run(tc.status+"/"+strconv.Itoa(tc.code), func(t *testing.T) {
			var id int
			err := db.QueryRow(`INSERT INTO jobs(status,request_payload,result_payload,error_message,api_key_id,team_id) VALUES($1,'{}',nullif($2,'')::jsonb,nullif($3,''),501,501) RETURNING id`, tc.status, tc.result, tc.errMessage).Scan(&id)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Exec("DELETE FROM jobs WHERE id=$1", id)
			r := httptest.NewRequest("GET", "/jobs/"+strconv.Itoa(id), nil)
			w := httptest.NewRecorder()
			if !g.handleJob(w, r, owner, nil) || w.Code != tc.code || !strings.Contains(w.Body.String(), tc.expected) {
				t.Fatalf("poll: %d %s", w.Code, w.Body.String())
			}
		})
	}
	w := httptest.NewRecorder()
	g.jobStatus(w, httptest.NewRequest("GET", "/jobs/0", nil), owner, 0)
	if w.Code != 404 {
		t.Fatal("unknown job status", w.Code)
	}
}

func TestQueuedResponseKeepsFirstStatus(t *testing.T) {
	w := &queuedResponse{header: make(http.Header)}
	w.WriteHeader(429)
	w.WriteHeader(500)
	_, err := w.Write([]byte("capacity"))
	if err != nil || w.status != 429 || w.body.String() != "capacity" {
		t.Fatal("incorrect queued response")
	}
}
