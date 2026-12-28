package nightly

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/worker"
)

type recoveryStep struct {
	action        string
	params, reply data
}

// Exercise the registry's real command framing. Reject additional mutations,
// missing ownership constraints and budget release before status confirmation.
func serveRecoverySteps(t *testing.T, ctx context.Context, registry *worker.Registry, runtime data, steps ...recoveryStep) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := websocket.Accept(w, r, nil); err == nil {
			_ = registry.Serve(ctx, conn, worker.Admission{Provider: 28, Worker: "fixture"})
		}
	}))
	t.Cleanup(server.Close)
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.CloseNow() })
	actions := []string{"get_runtime", "get_lanes", "delete_lane", "add_lane", "wake_lane", "reconfigure_lane", "check_nightly_gpu_budget", "release_nightly_gpu_budget"}
	if err = wsjson.Write(ctx, peer, data{"type": "hello", "configured_models": []string{"demo", "other"}, "actions": actions}); err != nil {
		t.Fatal(err)
	}
	if err = wsjson.Write(ctx, peer, data{"type": "status", "runtime": runtime}); err != nil {
		t.Fatal(err)
	}
	for {
		if s, e := registry.Snapshot(28); e == nil && s.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var cmd struct {
				Type, Action string
				ID           string `json:"cmd_id"`
				Params       data
			}
			if wsjson.Read(ctx, peer, &cmd) != nil {
				return
			}
			if cmd.Type != "command" {
				continue
			}
			if len(steps) == 0 || cmd.Action != steps[0].action || !sameJSON(cmd.Params, steps[0].params) {
				t.Errorf("unexpected command %s %v, remaining steps %v", cmd.Action, cmd.Params, steps)
				_ = peer.CloseNow()
				return
			}
			reply := maps.Clone(steps[0].reply)
			steps = steps[1:]
			reply["type"], reply["cmd_id"] = "command_result", cmd.ID
			if wsjson.Write(ctx, peer, reply) != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = peer.CloseNow()
		<-done
		if len(steps) != 0 {
			t.Errorf("missing commands starting at %s", steps[0].action)
		}
	})
}

func withRecoveryExecution(t *testing.T, run func(context.Context, *execution) error) error {
	t.Helper()
	db := isolatedDB(t)
	zone := "UTC"
	if time.Now().UTC().Hour() >= 22 {
		zone = "Etc/GMT+12"
	}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", zone)
	if _, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture';
 CREATE TABLE lane_locks(provider_id int,lane_id text,locked bool);
 UPDATE maintenance_window SET window_start='00:00',window_end='23:59';
 UPDATE nightly_benchmarks SET enabled=true,status='running',last_run_window_revision=window_revision`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	t.Cleanup(cancel)
	a := API{Registry: worker.NewRegistry(time.Hour), DB: db}
	held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		locked, e := a.withPair(ctx, 39, func(lock *sql.Conn) error {
			x := execution{api: &a, cluster: cluster, lock: lock, pair: 39, target: target{Pair: 39, Provider: 28, Model: 7, Name: "demo"}}
			return run(ctx, &x)
		})
		if !locked && e == nil {
			t.Fatal("missing pair lock")
		}
		return e
	})
	if !held && err == nil {
		t.Fatal("missing cluster lock")
	}
	return err
}

func TestScopedTemporaryLaneRecoveryChecksWorkerIdentityBeforeRelease(t *testing.T) {
	for _, tc := range []struct {
		name, model, reason, message string
		complete                     bool
	}{
		{"reassigned", "other", "nightly_lane_identity_mismatch", "lane no longer serves the expected model", true},
		{"previous worker reassigned", "other", "nightly_lane_identity", "Lane belongs to another model", true},
		{"already removed", "", "", `lane "temporary" not found`, true},
		{"previous worker already removed", "", "", "Lane 'temporary' not found", true},
		{"unrelated failure", "other", "nightly_gpu_budget", "lane no longer serves the expected model", false},
		{"different missing lane", "", "", `lane "other" not found`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
				lanes := []any{}
				if tc.model != "" {
					lanes = append(lanes, data{"lane_id": "temporary", "model": tc.model, "active_requests": 0, "runtime_state": "loaded"})
				}
				runtime := data{"lanes": lanes}
				reply := data{"success": false, "error": tc.message}
				if tc.reason != "" {
					reply["reason_code"] = tc.reason
				}
				steps := []recoveryStep{{"delete_lane", data{"lane_id": "temporary", "expected_model": "demo"}, reply}}
				if tc.complete {
					steps = append(steps, recoveryStep{"get_lanes", data{}, data{"success": true, "result": runtime}},
						recoveryStep{"release_nightly_gpu_budget", data{"lane_id": "temporary"}, data{"success": true, "result": data{"ok": true}}})
				}
				serveRecoverySteps(t, ctx, x.api.Registry, runtime, steps...)
				x.journal = data{"provider_id": 28, "model": "demo", "model_scoped": true, "temporary_lane": true, "lane_id": "temporary", "gpu_budget": true}
				if e := x.save(ctx, "running"); e != nil {
					return e
				}
				if e := x.reserve(ctx); e != nil {
					return e
				}
				e := x.finish(ctx, "interrupted_recovered", nil)
				state, readErr := x.api.statusRow(ctx, x.pair)
				if readErr != nil || state["recovery_required"] == tc.complete || x.hold.Current() == tc.complete {
					t.Errorf("unexpected recovery state %v, held=%v, read error %v", state, x.hold.Current(), readErr)
				}
				if tc.complete && tc.model != "" && e == nil {
					lease, err := x.api.Registry.AcquireWarm(ctx, []int64{28}, tc.model, 1)
					if err != nil {
						return err
					}
					lease.Release()
				}
				return e
			})
			var failure refused
			if tc.complete && err != nil || !tc.complete && (!errors.As(err, &failure) || failure.msg != tc.message) {
				t.Fatal(err)
			}
		})
	}
}

func TestMissingProductionLaneRestoresJournaledGPUBudget(t *testing.T) {
	err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
		config := data{"lane_id": "warm", "model": "demo", "vllm": true, "vllm_config": data{"max_num_seqs": 8}}
		lane := data{"lane_id": "warm", "model": "demo", "runtime_state": "loaded", "sleep_state": "awake", "lane_config": config, "active_requests": 0}
		runtime := data{"lanes": []any{lane}}
		budget := data{"0": 2048, "1": 1024}
		add := maps.Clone(config)
		add["nightly_gpu_budget"], add["nightly_restore_mib_by_gpu"] = true, budget
		ok := func(result data) data { return data{"success": true, "result": result} }
		serveRecoverySteps(t, ctx, x.api.Registry, runtime,
			recoveryStep{"get_runtime", data{}, ok(runtime)},
			recoveryStep{"get_runtime", data{}, ok(runtime)},
			recoveryStep{"check_nightly_gpu_budget", data{"lane_id": "warm"}, ok(data{"ok": true, "required_mib_by_gpu": budget})},
			recoveryStep{"get_lanes", data{}, ok(data{"lanes": []any{}})},
			recoveryStep{"add_lane", add, ok(lane)},
			recoveryStep{"get_lanes", data{}, ok(runtime)},
			recoveryStep{"release_nightly_gpu_budget", data{"lane_id": "warm"}, ok(data{"ok": true})})
		if _, _, _, e := x.prepare(ctx); e != nil {
			return e
		}
		// Reload the durable preparation record, as after a failed engine restart.
		var raw []byte
		if e := x.api.DB.QueryRowContext(ctx, "SELECT recovery FROM nightly_benchmarks WHERE model_provider_id=39").Scan(&raw); e != nil {
			return e
		}
		x.journal = nil
		if e := decode(raw, &x.journal); e != nil {
			return e
		}
		x.journal["benchmark_lane_mutated"], x.journal["mutated"] = true, true
		return x.finish(ctx, "failed", nil)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestExhaustedTrialBudgetSkipsWorkerReservation(t *testing.T) {
	err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
		if _, e := x.api.DB.ExecContext(ctx, `UPDATE nightly_benchmarks SET optimizer='{"nightly_session":{"trials_used":6,"trial_budget":6}}'`); e != nil {
			return e
		}
		state, _, e := x.run(ctx)
		if state != "completed" || x.hold != nil || x.journal != nil || len(x.api.rotation.holds) != 0 {
			t.Errorf("exhausted session touched worker or returned %q", state)
		}
		return e
	})
	if err != nil {
		t.Fatal(err)
	}
}
