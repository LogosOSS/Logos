package nightly

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"logos.local/orchestrator/worker"
)

func TestNightlyInterruptionDuringBaseline(t *testing.T) {
	t.Setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "")
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	zone := "UTC"
	if time.Now().UTC().Hour() >= 22 {
		zone = "Etc/GMT+12"
	}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", zone)
	for _, phase := range []string{"shutdown", "lost cluster lock"} {
		t.Run(phase, func(t *testing.T) {
			db := isolatedDB(t)
			ctx, stop := context.WithTimeout(t.Context(), 12*time.Second)
			defer stop()
			run, shutdown := context.WithCancel(ctx)
			defer shutdown()
			a := API{Registry: worker.NewRegistry(time.Hour), DB: db}
			var seqs, measurements atomic.Int32
			sibling := func(id, model string, seqs, active int) data {
				l := recheckLane(seqs)
				l["lane_id"], l["model"], l["active_requests"] = id, model, active
				delete(l, "occupied_gpu_devices")
				cfg := obj(l["lane_config"])
				cfg["lane_id"], cfg["model"] = id, model
				return l
			}
			replica := sibling("warm-replica", "demo", 32, 0)
			replica["is_static"] = true
			dynamic, other := sibling("dynamic", "demo", 24, 0), sibling("unrelated", "other", 16, 1)
			held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
				workload, e := baselineFixture(t, ctx, &a, &seqs, 16, "", func() {
					measurements.Add(1)
					if phase == "shutdown" {
						// The measured lane has changed while its siblings continue serving.
						seqs.Store(20)
						shutdown()
						return
					}
					var unlocked bool
					if err := cluster.QueryRowContext(ctx, "SELECT pg_advisory_unlock_shared($1::bigint)", clusterLockID).Scan(&unlocked); err != nil || !unlocked {
						t.Error("could not drop cluster lock", unlocked, err)
					}
				}, replica, dynamic, other)
				if e != nil {
					return e
				}
				if _, e = db.ExecContext(ctx, `ALTER TABLE providers ADD name text DEFAULT 'fixture';
     CREATE TABLE lane_locks(provider_id int,lane_id text,locked bool);
     CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb);
     UPDATE maintenance_window SET window_start='00:00',window_end='23:59'`); e != nil {
					return e
				}
				w, e := a.readWindow(ctx)
				if e != nil {
					return e
				}
				start, _, e := w.bounds(time.Now())
				if e != nil {
					return e
				}
				if _, e = db.ExecContext(ctx, `UPDATE nightly_benchmarks SET enabled=true,recovery=NULL,status='running',workload_id=$1,
      last_run_window_revision=window_revision,last_run_date=$2,optimizer='{"nightly_session":{"trials_used":0,"trial_budget":4}}'`, workload, start.Format(time.DateOnly)); e != nil {
					return e
				}
				return a.runPair(run, cluster, 39)
			})
			state, e := a.statusRow(ctx, 39)
			if e != nil || !held || measurements.Load() != 1 {
				t.Fatal("baseline was not interrupted", e, held, measurements.Load(), err, state)
			}
			if phase == "shutdown" {
				snap, e := a.Registry.Snapshot(28)
				warm := recheckLane(16)
				warm["is_static"] = true
				if e != nil || !sameJSON(runtimeData(snap)["lanes"], []data{warm, replica, dynamic, other}) {
					t.Error("did not restore the primary lane alongside unchanged production", e, runtimeData(snap)["lanes"])
				}
				if err != nil || state["status"] != "continuing" || state["recovery_required"] != false || numeric(sub(state, "optimizer", "nightly_session", "recovery_resumes")) != 1 || seqs.Load() != 0 || len(a.rotation.holds) != 0 {
					t.Error("the interrupted block was not restored for resumption", err, state, seqs.Load())
				}
			} else if !errors.Is(err, stopped("lease_lost")) || state["recovery_required"] != true || seqs.Load() != 16 || len(a.rotation.holds) != 1 {
				t.Error("loss of the cluster lock must leave recovery to the next owner", err, state, seqs.Load())
			}
		})
	}
}

func TestShutdownBeforeSavingSuccessfulMeasurementKeepsReport(t *testing.T) {
	err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
		var seqs atomic.Int32
		seqs.Store(16)
		recheckWorker(t, ctx, x.api.Registry, &seqs, 16)
		x.journal = data{"provider_id": 28, "model": "demo", "model_scoped": true, "lane_id": "warm", "gpu_budget": true, "lane_config": recheckLane(16)["lane_config"], "vllm_config": data{"max_num_seqs": 16}}
		if err := x.reserve(ctx); err != nil {
			return err
		}
		if err := x.save(ctx, "running"); err != nil {
			return err
		}
		x.report = []data{{"status": "success", "kind": "baseline", "benchmark_id": 17}}
		run, shutdown := context.WithCancel(ctx)
		shutdown()
		if err := x.save(run, "running"); !errors.Is(err, context.Canceled) {
			t.Errorf("shutdown misclassified as %v", err)
		}
		if err := x.finish(ctx, "interrupted_recovered", nil); err != nil {
			return err
		}
		row, err := x.api.statusRow(ctx, x.pair)
		if row["recovery_required"] != false || !sameJSON(row["report"], x.report) || seqs.Load() != 0 || x.hold.Current() {
			t.Error("lost a completed measurement during shutdown", row)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}
