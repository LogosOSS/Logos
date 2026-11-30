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
	g.exactDeployments = prepare(deploymentProjection + " AND lower(m.name)=lower($2) ORDER BY p.id")
	g.allDeployments = prepare(deploymentProjection + " ORDER BY p.id")
	g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
	g.startJobs(ctx)
	req := httptest.NewRequest("POST", "https://logos.example/jobs/openai/chat/completions", strings.NewReader(`{"model":"bench-cloud-model","messages":[{"role":"user","content":"async"}],"stream":true}`))
	req.Header.Set("Authorization", "Bearer lg-bench-gw-0000")
	req.Header.Set("X-Logos-Provider", strconv.Itoa(pid))
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Fatalf("submit: %d %s", rec.Code, rec.Body.String())
	}
	id := string(parseObject(rec.Body.Bytes())["job_id"])
	defer db.Exec("DELETE FROM jobs WHERE id=$1", id)
	location := rec.Header().Get("Location")
	if location != "https://logos.example/jobs/"+id {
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
