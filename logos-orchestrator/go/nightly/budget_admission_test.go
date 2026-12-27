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

func budgetTestAPI(t *testing.T, ctx context.Context, runtime data, locked bool) (*API, *websocket.Conn) {
	t.Helper()
	db := isolatedDB(t)
	_, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture';
CREATE TABLE lane_locks(provider_id int,lane_id text,locked bool);
CREATE TABLE jobs(id int PRIMARY KEY,environment text,status text);
CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb);
UPDATE maintenance_window SET window_start='00:00',window_end='23:59';
UPDATE nightly_benchmarks SET enabled=true,status='waiting',last_run_window_revision=window_revision`)
	if err != nil {
		t.Fatal(err)
	}
	if locked {
		if _, err = db.Exec("INSERT INTO lane_locks VALUES(28,'*',true)"); err != nil {
			t.Fatal(err)
		}
	}
	registry := worker.NewRegistry(time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		conn, e := websocket.Accept(w, q, nil)
		if e == nil {
			_ = registry.Serve(ctx, conn, worker.Admission{Provider: 28, Worker: "fixture"})
		}
	}))
	t.Cleanup(server.Close)
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.CloseNow() })
	if err = wsjson.Write(ctx, peer, data{"type": "hello", "configured_models": []string{"demo"}, "actions": []string{"get_runtime", "get_lanes", "reconfigure_lane", "add_lane", "sleep_lane"}}); err != nil {
		t.Fatal(err)
	}
	if err = wsjson.Write(ctx, peer, data{"type": "status", "runtime": runtime}); err != nil {
		t.Fatal(err)
	}
	for {
		if s, err := registry.Snapshot(28); err == nil && s.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	return &API{Registry: registry, DB: db}, peer
}

func TestNightlyAdmissionBeforeAndAfterClaim(t *testing.T) {
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	zone := "UTC"
	if time.Now().UTC().Hour() >= 22 {
		zone = "Etc/GMT+12"
	}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", zone)
	t.Setenv("LOGOS_NIGHTLY_MAX_PAIRS", "1")
	for _, tc := range []struct {
		name, kind string
		supported  any
		locked     bool
		reason     string
	}{
		{"metal", "metal", false, false, "Nightly GPU budgets"},
		{"unsupported", "nvidia", false, false, "Nightly GPU budgets"},
		{"missing flag", "nvidia", nil, false, "Nightly GPU budgets"},
		{"locked", "nvidia", true, true, "The selected worker is locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			runtime := data{"lanes": []any{}, "devices": data{"mode": tc.kind, "devices": []any{data{"kind": tc.kind, "memory_total_mb": 16000}}}}
			if tc.supported != nil {
				runtime["supports_nightly_gpu_budget"] = tc.supported
			}
			a, peer := budgetTestAPI(t, ctx, runtime, tc.locked)
			checkPreview := func() {
				t.Helper()
				preview := httptest.NewRecorder()
				a.overview(preview, httptest.NewRequestWithContext(ctx, "POST", base+"overview", nil))
				var out data
				if preview.Code != 200 || decode(preview.Body.Bytes(), &out) != nil || len(arr(out["schedules"])) != 1 {
					t.Fatal(preview.Code, preview.Body)
				}
				entry := obj(arr(out["schedules"])[0])
				if entry["state"] != "blocked" || !strings.Contains(str(entry["reason"]), tc.reason) {
					t.Fatal(entry)
				}
			}
			checkPreview()
			scheduleRow := func() schedule {
				t.Helper()
				rows, e := a.schedules(ctx, false)
				if e != nil || len(rows) != 1 {
					t.Fatal(e)
				}
				return rows[0]
			}
			if row := scheduleRow(); row.state != "waiting" || row.day != "" || len(row.report) != 0 || !row.enabled {
				t.Fatal("preview mutated schedule")
			}
			held, e := a.withCluster(ctx, false, func(cluster *sql.Conn) error {
				if err := a.waves(ctx, cluster, 1); err != nil {
					return err
				}
				row := scheduleRow()
				if row.day != "" || row.state != "unavailable" || row.recovery != nil || len(row.report) != 1 || !strings.Contains(str(row.report[0]["reason"]), tc.reason) {
					t.Fatalf("invalid preflight: %+v", row)
				}
				// Recreate loss of eligibility after a slot has been claimed.
				w, err := a.readWindow(ctx)
				if err != nil {
					return err
				}
				start, _, err := w.bounds(time.Now())
				if err != nil {
					return err
				}
				day := start.Format(time.DateOnly)
				claimed, err := a.claim(ctx, w, day, 39, 28, []int64{39})
				if err != nil || !claimed {
					t.Fatal("claim", claimed, err)
				}
				if err = a.runPair(ctx, cluster, 39); err != nil {
					return err
				}
				row = scheduleRow()
				if row.state != capacityWaiting || row.usesSlot(day) || row.recovery != nil || len(row.report) != 1 || !strings.Contains(str(row.report[0]["reason"]), tc.reason) {
					t.Errorf("ineligible worker consumed a slot: %+v", row)
				}
				checkPreview()
				// Losing eligibility between rounds cannot refund a trial
				// already charged to this window.
				_, err = a.DB.ExecContext(ctx, `UPDATE nightly_benchmarks SET status='running',
                    optimizer=jsonb_set(optimizer,'{nightly_session}',(optimizer->'nightly_session')||
                        '{"rounds":1,"trials_used":1,"slot_released":false}'::jsonb)
                    WHERE model_provider_id=39`)
				if err != nil {
					return err
				}
				if err = a.runPair(ctx, cluster, 39); err != nil {
					return err
				}
				row = scheduleRow()
				if !row.usesSlot(day) || numeric(row.session(day)["rounds"]) != 1 || numeric(row.session(day)["trials_used"]) != 1 {
					t.Errorf("refunded an earlier trial: %+v", row)
				}
				return nil
			})
			if !held || e != nil {
				t.Fatal(held, e)
			}
			var jobs int
			if e = a.DB.QueryRow("SELECT count(*) FROM jobs").Scan(&jobs); e != nil || jobs != 0 {
				t.Fatal(jobs, e)
			}
			// No drain, reconfiguration, load or other worker command.
			probe, stop := context.WithTimeout(ctx, 25*time.Millisecond)
			defer stop()
			if _, _, err := peer.Read(probe); err == nil || probe.Err() != context.DeadlineExceeded {
				t.Fatal("unexpected worker activity", err)
			}
		})
	}
}
