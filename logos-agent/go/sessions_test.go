package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSessionReadsAndConditionalMessages(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "1")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "1")
	root := t.TempDir()
	t.Setenv("LOGOS_AGENT_ARTIFACT_ROOT", root)
	t.Setenv("LOGOS_AGENT_SCREENSHOT_MAX_BYTES", "20")
	dir := filepath.Join(root, "7")
	if err := os.MkdirAll(filepath.Join(dir, "screenshots"), 0700); err != nil {
		t.Fatal(err)
	}
	write := func(path, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string, tag string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/sessions/"+path, nil)
		req.Header.Set("If-None-Match", tag)
		api.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s got %d: %s", path, w.Code, w.Body)
		}
		return w
	}
	get("7/events?after_id=23&limit=1", "", 200)
	get("7/events?limit=0", "", 422)
	get("7/events?limit=2001", "", 422)
	get("7/events?after_id=-1", "", 422)
	get("bad/events", "", 422)
	get("99/messages", "", 404)
	get("7/screenshots/.hidden", "", 400)
	get("7/screenshots/image.png", "", 404)
	w := get("7/messages", "", 200)
	if strings.TrimSpace(w.Body.String()) != `{"messages":[],"omitted":0}` {
		t.Fatal(w.Body)
	}
	write("messages.json", `{"messages":[{"id":"aaaabbbbccccddddeeeeffff00001111","text":"hello","actor":"child-0123abcd","ignored":"metadata"}]}`)
	w = get("7/messages", "", 200)
	tag := w.Header().Get("ETag")
	if tag == "" || w.Header().Get("Vary") != "Authorization" || strings.Contains(w.Body.String(), "metadata") || !strings.Contains(w.Body.String(), `"truncated":false`) {
		t.Fatal(w.Result(), w.Body)
	}
	if same := get("7/messages", tag, 304); same.Body.Len() != 0 || same.Header().Get("ETag") != tag {
		t.Fatalf("invalid 304: %s", same.Body)
	}
	for _, data := range []string{`{"messages":null}`, `{"omitted":-1}`, `{"omitted":null}`, `{"messages":[{"id":"bad","actor":"main","text":"ok"}]}`, `{"messages":[{"id":"aaaabbbbccccddddeeeeffff00001111","text":"ok","actor":"main","truncated":null}]}`, `null`, `[]`, string([]byte{0xff})} {
		write("messages.json", data)
		get("7/messages", "", 503)
	}
	write("screenshots/image.png", "fixture")
	pic := get("7/screenshots/image.png", "", 200)
	if pic.Body.String() != "fixture" || pic.Header().Get("Content-Type") != "image/png" || pic.Header().Get("Content-Length") != "7" {
		t.Fatal(pic.Result())
	}
	if err := os.Symlink("image.png", filepath.Join(dir, "screenshots", "link.png")); err != nil {
		t.Fatal(err)
	}
	get("7/screenshots/link.png", "", 404)
	write("screenshots/big.png", strings.Repeat("x", 21))
	get("7/screenshots/big.png", "", 404)
	if err := os.Rename(filepath.Join(dir, "screenshots"), filepath.Join(dir, "pics")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pics", filepath.Join(dir, "screenshots")); err != nil {
		t.Fatal(err)
	}
	get("7/screenshots/image.png", "", 404)
}

type unavailableFixture struct{ fixtureStore }

func (unavailableFixture) workerReady(context.Context, string) (bool, error) { return false, nil }
func TestAssignedSessionScreenshot(t *testing.T) {
	api := setup(t, unavailableFixture{}, "/unused")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "1")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "1")
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest("GET", "/sessions/8/screenshots/frame.jpg", nil))
		return w
	}
	if w := get(); w.Code != 503 || !strings.Contains(w.Body.String(), "unavailable") {
		t.Fatalf("stale worker: %d %s", w.Code, w.Body)
	}
	api.store = fixtureStore{}
	for _, code := range []string{"404", "200"} {
		end := make(chan *httptest.ResponseRecorder, 1)
		go func() { end <- get() }()
		deadline := time.Now().Add(2 * time.Second)
		var commands []workerCommand
		for len(commands) == 0 && time.Now().Before(deadline) {
			commands = api.commands.take(fixtureWorker)
			time.Sleep(time.Millisecond)
		}
		if len(commands) != 1 || commands[0].Operation != "screenshot" || commands[0].Arguments["name"] != "frame.jpg" || commands[0].Arguments["session_id"] != int64(8) {
			t.Fatalf("command: %v", commands)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/replies/"+commands[0].ID+"?code="+code, "fixture bytes"))
		if w.Code != 200 {
			t.Fatal(w.Body)
		}
		response := <-end
		if code == "200" && (response.Code != 200 || response.Body.String() != "fixture bytes") || code == "404" && (response.Code != 404 || strings.Contains(response.Body.String(), "fixture bytes")) {
			t.Fatalf("remote screenshot: %d %s", response.Code, response.Body)
		}
	}
}

func testSessionQueries(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`CREATE TEMP TABLE users(keycloak_id uuid,role text,is_active bool);
	CREATE TEMP TABLE agent_events(id bigint,session_id bigint,ts timestamptz,kind text,payload jsonb);
	INSERT INTO agent_events VALUES(1,1,now(),'log','{}'),(2,1,now(),'status','{"status":"running"}'),(3,3,now(),'log','{}');`); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec("INSERT INTO users VALUES($1,'logos_admin',true)", fixtureID); err != nil {
		t.Fatal(err)
	}
	if role, err := d.role(ctx, fixtureID); err != nil || role != "logos_admin" {
		t.Fatal(role, err)
	}
	if _, err := d.Exec("UPDATE users SET is_active=false"); err != nil {
		t.Fatal(err)
	}
	if role, err := d.role(ctx, fixtureID); err != nil || role != "" {
		t.Fatal(role, err)
	}
	s, err := d.session(ctx, 1)
	if err != nil || s.Owner != "worker" || s.Status != "running" {
		t.Fatal(s, err)
	}
	if _, err := d.session(ctx, 99); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	ready, err := d.workerReady(ctx, "worker")
	if !ready || err != nil {
		t.Fatal(ready, err)
	}
	if _, err := d.Exec("UPDATE agent_worker_registry SET last_contact=now() - interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	if ready, err := d.workerReady(ctx, "worker"); ready || err != nil {
		t.Fatal(ready, err)
	}
	events, err := d.events(ctx, 1, 1, 1)
	if err != nil || len(events) != 1 || events[0].ID != 2 || !json.Valid(events[0].Payload) {
		t.Fatalf("%+v %v", events, err)
	}
	testReceiptTransactions(t, d)
	testWorkerReadSQL(t, d)
	testSessionListSQL(t, d)
	testLifecycleSQL(t, d)
	testAdmissionSQL(t, d)
	testWorkspacesSQL(t, d)
	testRecoverySQL(t, d)
	testInferenceSQL(t, d)
	testInstructionsSQL(t, d)
	testControlsSQL(t, d)
	testQueueAndActivitySQL(t, d)
	testManualSessionSQL(t, d)
	testRetriesSQL(t, d)
	testCheckoutSQL(t, d)
	testAnalysisIngestSQL(t, d)
	testWorkflowStepsSQL(t, d)
	testAnalysisPollingSQL(t, d)
	testTriggerQueueSQL(t, d)
	testFullRepositoryPoll(t, d)
}
