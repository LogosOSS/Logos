package nightly

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/worker"
)

type calibrationGuard bool

func (g calibrationGuard) ColdAllowed(context.Context, int64, string, string, bool) (bool, error) {
	return bool(g), nil
}

func TestBenchmarkAdmissionWaitsForCalibrationBeforeItsFirstClaim(t *testing.T) {
	db := isolatedDB(t)
	_, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture',ADD base_url text,ADD api_key text;
	ALTER TABLE model_provider ADD endpoint text,ADD api_key text;
	CREATE TABLE maintenance_calibration(provider_id int); CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
	CREATE TABLE jobs(id int primary key,environment text,status text,request_payload jsonb);
	UPDATE maintenance_window SET window_start='00:00', window_end='23:59'`)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGOS_CALIB_ENABLED", "true")
	zone := "UTC"
	if time.Now().UTC().Hour() >= 22 {
		zone = "Etc/GMT+12"
	}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", zone)
	r := worker.NewRegistry(time.Hour)
	r.ColdGuards = calibrationGuard(true)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		conn, err := websocket.Accept(w, q, nil)
		if err == nil {
			_ = r.Serve(ctx, conn, worker.Admission{Provider: 17, Worker: "fixture"})
		}
	}))
	defer srv.Close()
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.CloseNow()
	hello := data{"type": "hello", "configured_models": []string{"missing"}, "actions": []string{"start_calibration_session", "stop_calibration_session", "get_calibration_status"}}
	if err := wsjson.Write(ctx, peer, hello); err != nil {
		t.Fatal(err)
	}
	lane := data{"lane_id": "in-use", "model": "busy", "runtime_state": "loaded", "active_requests": 1}
	if err := wsjson.Write(ctx, peer, data{"type": "status", "runtime": data{"lanes": []data{lane}}}); err != nil {
		t.Fatal(err)
	}
	for {
		if s, err := r.Snapshot(17); err == nil && s.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	a := API{Registry: r, DB: db}
	req := runRequest{runSettings: initialRun(), Pair: 39}
	work := "unused"
	req.Workload = &work
	// Pair 39 belongs to another, offline provider. Queued calibration wins
	// cluster-wide until the maintenance window closes.
	_, err = a.admitBenchmark(ctx, req, "", nil, nil)
	if failure, ok := err.(maintenanceError); !ok || failure.code != 409 || !strings.Contains(err.Error(), "Calibration has priority") {
		t.Fatalf("wanted calibration priority before worker admission; got %v", err)
	}
	if _, err := db.Exec("UPDATE nightly_benchmarks SET enabled=true,status='waiting',last_run_window_revision=window_revision"); err != nil {
		t.Fatal(err)
	}
	t.Run("scheduled waves", func(t *testing.T) {
		locked, err := a.withCluster(ctx, false, func(cluster *sql.Conn) error { return a.waves(ctx, cluster, 1) })
		if err != nil || !locked {
			t.Fatal(locked, err)
		}
		state, err := a.statusRow(ctx, 39)
		if err != nil || state["status"] != "waiting" {
			t.Fatalf("scheduled wave processed another worker during pending calibration: %v, %v", state["status"], err)
		}
	})
	t.Run("trial admission", func(t *testing.T) {
		x := execution{api: &a, pair: 39, target: target{Provider: 28}}
		_, err := x.trial(ctx, nil, nil, nil, measurement{}, nil, nil, nil, "trial", "", 1, 3, 0)
		if err != stopped("calibration_pending") {
			t.Fatalf("scheduled trial bypassed queued calibration: %v", err)
		}
	})
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	_, err = a.admitBenchmark(ctx, req, "", nil, nil)
	if failure, ok := err.(maintenanceError); !ok || failure.code != 503 {
		t.Fatalf("disabled automatic calibration blocked admission: %v", err)
	}
}
