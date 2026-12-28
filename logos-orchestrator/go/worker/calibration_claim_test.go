package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func calibrationFixture(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	root, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { root.Close() })
	d, e := url.Parse(dsn)
	if e != nil {
		t.Fatal(e)
	}
	if d.Path != "/logos_orchestrator_test" && !strings.HasPrefix(d.Path, "/logos_ops_check_") {
		t.Fatal("requires disposable orchestrator test database")
	}
	// Advisory locks belong to a database. Isolated schemas would still
	// contend with the nightly package's cross-connection lease tests.
	database := fmt.Sprintf("calibration_claims_%d", time.Now().UnixNano())
	if _, e = root.Exec("CREATE DATABASE " + database); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if _, e := root.Exec("DROP DATABASE " + database); e != nil {
			t.Error(e)
		}
	})
	d.Path = "/" + database
	db, e := sql.Open("postgres", d.String())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	if _, e = db.Exec(`CREATE TABLE maintenance_calibration(provider_id int primary key,token text unique,automatic bool,confirmed bool default false,created_at timestamptz default now());
 CREATE TABLE maintenance_benchmark(job_id int);CREATE TABLE nightly_benchmarks(recovery jsonb);CREATE TABLE jobs(environment text,status text)`); e != nil {
		t.Fatal(e)
	}
	return db
}
func TestPostgresDurableCalibrationFencesNightlyAndReconcilesUncertainDispatch(t *testing.T) {
	db := calibrationFixture(t)
	r := NewRegistry(time.Minute)
	r.CalibrationDB = db
	ctx, peer := coldPeer(t, r)
	for {
		s, _ := r.sessionCalibration(7)
		if s != nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal(ctx.Err())
		}
		time.Sleep(time.Millisecond)
	}
	type wire struct {
		ID     string `json:"cmd_id"`
		Action string
	}
	response := func(action string, success bool, res any) {
		t.Helper()
		var w wire
		if e := wsjson.Read(ctx, peer, &w); e != nil || w.Action != action {
			t.Fatal(w, e)
		}
		if e := wsjson.Write(ctx, peer, map[string]any{"type": "command_result", "cmd_id": w.ID, "success": success, "result": res}); e != nil {
			t.Fatal(e)
		}
	}
	dbExec := func(q string) {
		t.Helper()
		if _, e := db.Exec(q); e != nil {
			t.Fatal(e)
		}
	}
	claim := func() (string, bool) {
		t.Helper()
		var token string
		var confirmed bool
		e := db.QueryRow("SELECT token,confirmed FROM maintenance_calibration WHERE provider_id=7").Scan(&token, &confirmed)
		if e != nil && e != sql.ErrNoRows {
			t.Fatal(e)
		}
		return token, confirmed
	}
	dbExec("INSERT INTO jobs VALUES('model-provider-benchmark','running')")
	if f, e := r.Command(ctx, 7, "start_calibration_session", nil); e != nil || f.Success || f.Reason != "maintenance_busy" {
		t.Fatal(f, e)
	}
	dbExec("DELETE FROM jobs")
	call, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, e := r.Command(call, 7, "start_calibration_session", nil); done <- e }()
	var w wire
	if e := wsjson.Read(ctx, peer, &w); e != nil || w.Action != "start_calibration_session" {
		t.Fatal(w, e)
	}
	token, confirmed := claim()
	if token == "" || confirmed {
		t.Fatal(token, confirmed)
	}
	cancel()
	if e := <-done; e == nil {
		t.Fatal("lost reply expected")
	}
	if current, c := claim(); current != token || c {
		t.Fatal(current, c)
	}
	// A fresh worker status does not settle a lost start inside the grace interval.
	if e := r.ReconcileCalibration(ctx); e != nil {
		t.Fatal(e)
	}
	if current, _ := claim(); current != token {
		t.Fatal("released during grace")
	}
	dbExec("UPDATE maintenance_calibration SET created_at=now()-interval '21 min'")
	go func() { done <- r.ReconcileCalibration(ctx) }()
	response("get_calibration_status", true, map[string]any{"calibrating": true})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if current, _ := claim(); current != token {
		t.Fatal("released live session")
	}
	go func() { done <- r.ReconcileCalibration(ctx) }()
	response("get_calibration_status", true, map[string]any{"calibrating": false})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if current, _ := claim(); current != "" {
		t.Fatal("did not release settled idle claim")
	}
	clear := func() {
		r.mu.Lock()
		node := r.sessions[7]
		node.calibrating = false
		node.calibration.optimisticUntil = time.Time{}
		r.mu.Unlock()
	}
	clear()
	go func() {
		f, e := r.Command(ctx, 7, "start_calibration_session", nil)
		if e == nil && !f.Success {
			e = fmt.Errorf("rejected: %s", f.Error)
		}
		done <- e
	}()
	response("start_calibration_session", true, map[string]any{"ok": true})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if token, confirmed := claim(); token == "" || !confirmed {
		t.Fatal(token, confirmed)
	}
	go func() { _, e := r.Command(ctx, 7, "stop_calibration_session", nil); done <- e }()
	response("stop_calibration_session", true, map[string]any{"ok": true})
	response("get_calibration_status", true, map[string]any{"calibrating": false})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if current, _ := claim(); current != "" {
		t.Fatal("confirmed stop retained its claim")
	}
	clear()
	go func() {
		f, e := r.Command(ctx, 7, "start_calibration_session", nil)
		if f.Success {
			e = fmt.Errorf("unexpected acceptance")
		}
		done <- e
	}()
	response("start_calibration_session", false, map[string]any{})
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if current, _ := claim(); current != "" {
		t.Fatal("rejected start retained its claim")
	}
	// A connected, unconfirmed start cannot be forcibly released by the recovery route.
	dbExec("INSERT INTO maintenance_calibration(provider_id,token,automatic) VALUES(7,'new',true)")
	o := Operations{Registry: r, Secret: "fixture"}
	release := func(id int, token string, want int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("POST", "/internal/maintenance/calibration/release", strings.NewReader(fmt.Sprintf(`{"provider_id":%d,"claim_token":%q}`, id, token)))
		req.Header.Set("Authorization", "Bearer fixture")
		resp := httptest.NewRecorder()
		o.releaseCalibrationClaim(resp, req)
		if resp.Code != want {
			t.Fatal(resp.Code, resp.Body.String())
		}
		var data map[string]any
		if e := json.Unmarshal(resp.Body.Bytes(), &data); e != nil {
			t.Fatal(e)
		}
		return data
	}
	release(7, "new", 409)
	release(7, "other", 404)
	dbExec("INSERT INTO maintenance_calibration(provider_id,token,automatic) VALUES(8,'offline',false)")
	if out := release(8, "offline", 200); out["forced"] != true {
		t.Fatal(out)
	}
}
