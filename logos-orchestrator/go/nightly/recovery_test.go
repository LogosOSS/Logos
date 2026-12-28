package nightly

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"logos.local/orchestrator/worker"
)

func TestRecoveryRequiresOriginalActiveLanes(t *testing.T) {
	j := data{"lane_id": "main", "vllm_config": data{"dtype": "auto"}, "removed_lanes": []any{data{"model": "demo/test:1"}}}
	restored := data{"lane_id": "demo_test_1", "lane_config": data{"model": "demo/test:1"}, "runtime_state": "loaded", "sleep_state": "awake"}
	current := data{"lanes": []any{data{"lane_id": "main", "lane_config": data{"vllm_config": data{"dtype": "auto"}}}, restored}}
	if e := originalLanes(j, current); e != nil {
		t.Fatal(e)
	}
	restored["transition"] = "sleep"
	if e := originalLanes(j, current); e == nil {
		t.Fatal("transition accepted")
	}
	delete(restored, "transition")
	j["temporary_lane"] = true
	if e := originalLanes(j, current); e == nil {
		t.Fatal("temporary lane still present")
	}
	current["lanes"] = []any{restored}
	if e := originalLanes(j, current); e != nil {
		t.Fatal(e)
	}
}

func TestRecoveryLocksFenceOnlyOwnedJobsAndRequireGPUAcknowledgement(t *testing.T) {
	db := isolatedDB(t)
	a := API{DB: db}
	ctx := context.Background()
	_, e := db.Exec(`CREATE TABLE jobs (id int primary key,environment text,status text,request_payload jsonb,error_message text,updated_at timestamptz);
 INSERT INTO jobs VALUES(1,'model-provider-benchmark','running','{"nightly":true,"model_provider_id":39}',NULL,now()),(2,'model-provider-benchmark','running','{"nightly":false,"model_provider_id":39}',NULL,now()),(3,'prod','running','{"nightly":true,"model_provider_id":39}',NULL,now());
 UPDATE nightly_benchmarks SET enabled=true,status='running',recovery='{"provider_id":28,"lane_id":"example","mutated":false,"gpu_budget":true}'`)
	if e != nil {
		t.Fatal(e)
	}
	held, e := a.withCluster(ctx, true, func(conn *sql.Conn) error {
		if !leaseHeld(ctx, conn, 0) {
			t.Fatal("cluster ownership")
		}
		err := a.releaseJournal(ctx, 39, true)
		var status maintenanceError
		if !errors.As(err, &status) || status.code != 409 {
			t.Fatal(err)
		}
		return nil
	})
	if e != nil || !held {
		t.Fatal(held, e)
	}
	_, e = a.withPair(ctx, 39, func(conn *sql.Conn) error {
		if !leaseHeld(ctx, conn, 39) {
			t.Fatal("pair ownership")
		}
		if err := a.releaseJournal(ctx, 39, true); err == nil {
			t.Fatal("simultaneous release")
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e := journalJob(ctx, tx, 39, 1, "trial"); e == nil {
		t.Fatal("wrong window revision accepted")
	}
	tx.Rollback()
	if _, e = db.Exec("UPDATE nightly_benchmarks SET last_run_window_revision=window_revision"); e != nil {
		t.Fatal(e)
	}
	tx, e = db.BeginTx(ctx, nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = journalJob(ctx, tx, 39, 1, "trial"); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(); e != nil {
		t.Fatal(e)
	}
	if err := a.releaseJournal(ctx, 39, true); err == nil {
		t.Fatal("released GPUs without worker")
	}
	var fenced, other, journal bool
	e = db.QueryRow(`SELECT (SELECT status='failed' AND request_payload->>'recovery_fenced'='true' FROM jobs WHERE id=1),(SELECT count(*)=2 FROM jobs WHERE id IN (2,3) AND status='running'),(SELECT recovery IS NOT NULL AND recovery->'trial_jobs'='[1]'::jsonb FROM nightly_benchmarks WHERE model_provider_id=39)`).Scan(&fenced, &other, &journal)
	if e != nil || !fenced || !other || !journal {
		t.Fatal(e, fenced, other, journal)
	}
	if _, e = db.Exec("UPDATE nightly_benchmarks SET recovery=recovery-'gpu_budget'"); e != nil {
		t.Fatal(e)
	}
	if e = a.releaseJournal(ctx, 39, false); e != nil {
		t.Fatal(e)
	}
	var finished bool
	if e = db.QueryRow("SELECT status='interrupted_recovered' AND recovery IS NULL FROM nightly_benchmarks").Scan(&finished); e != nil || !finished {
		t.Fatal(e, finished)
	}
	var missing maintenanceError
	if e = a.releaseJournal(ctx, 39, true); !errors.As(e, &missing) || missing.code != 404 {
		t.Fatal(e)
	}
}

func TestRecoveryDefersForUnrelatedJobsAndRestoresWithoutMutation(t *testing.T) {
	db := isolatedDB(t)
	ctx := t.Context()
	a := API{DB: db, Registry: worker.NewRegistry(time.Minute)}
	_, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture';
 CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb);
 CREATE TABLE jobs(id int primary key,environment text,status text,request_payload jsonb);
 CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
 INSERT INTO jobs VALUES(9,'model-provider-benchmark','running','{"nightly":false}');
 UPDATE nightly_benchmarks SET enabled=false,status='running',last_run_date='2026-03-01',recovery='{"provider_id":28,"model":"demo","model_scoped":true,"mutated":false}'`)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.RestoreJournals(ctx); err != nil {
		t.Fatal(err)
	}
	row := schedule{pair: 39, model: 7, recovery: data{"provider_id": 28, "model": "demo", "model_scoped": true, "mutated": false}}
	rows := []schedule{row, {pair: 40, recovery: data{"provider_id": 30}}}
	held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		if locked, e := a.recover(ctx, cluster, row, rows); !locked || !errors.Is(e, stopped("recovery_pending")) {
			t.Fatal(locked, e)
		}
		if _, e := db.Exec("UPDATE jobs SET status='success'"); e != nil {
			return e
		}
		if locked, e := a.recover(ctx, cluster, row, rows); !locked || e != nil {
			t.Fatal(locked, e)
		}
		return nil
	})
	if err != nil || !held {
		t.Fatal(held, err)
	}
	state, err := a.statusRow(ctx, 39)
	if err != nil || state["status"] != "interrupted_recovered" || state["recovery_required"] != false {
		t.Fatal(state, err)
	}
	var reason string
	if err := db.QueryRow("SELECT payload->>'interruption_reason' FROM benchmark_completion_events").Scan(&reason); err != nil || reason == "" {
		t.Fatal(reason, err)
	}
}

func TestInterruptedNightlyResumesTwiceBeforeNotifying(t *testing.T) {
	db := isolatedDB(t)
	a := API{DB: db}
	if _, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture';
 CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb);
 UPDATE nightly_benchmarks SET enabled=true,last_run_date='2026-03-01'`); err != nil {
		t.Fatal(err)
	}
	for attempt, want := range []string{"continuing", "continuing", "interrupted_recovered"} {
		if err := a.saveJournal(t.Context(), 39, "running", nil, data{"mutated": false}); err != nil {
			t.Fatal(err)
		}
		if err := a.finishRound(t.Context(), 39, "interrupted_recovered", []data{{"reason": "connection closed"}}, nil, nil, true); err != nil {
			t.Fatal(err)
		}
		var state string
		var events int
		if err := db.QueryRow("SELECT status,(SELECT count(*) FROM benchmark_completion_events) FROM nightly_benchmarks").Scan(&state, &events); err != nil || state != want || events != attempt/2 {
			t.Fatal(attempt, state, events, err)
		}
	}
	var limit bool
	if err := db.QueryRow(`SELECT payload->>'recovery_resumes'='2' AND payload->>'recovery_retry_limit_reached'='true' AND payload->>'interruption_reason'='connection closed' FROM benchmark_completion_events`).Scan(&limit); err != nil || !limit {
		t.Fatal(limit, err)
	}
}

func TestAdoptionRequiresAnEnabledScheduleAndCurrentPolicy(t *testing.T) {
	db := isolatedDB(t)
	if _, err := db.Exec(`ALTER TABLE providers ADD name text DEFAULT 'fixture';
 CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb)`); err != nil {
		t.Fatal(err)
	}
	a := API{DB: db, Registry: worker.NewRegistry(time.Minute)}
	ctx := t.Context()
	held, err := a.withCluster(ctx, true, func(cluster *sql.Conn) error {
		_, e := a.withPair(ctx, 39, func(lock *sql.Conn) error {
			for _, tc := range []struct {
				enabled, current, mutated bool
				want                      string
			}{
				{false, true, false, ""}, {true, false, false, ""}, {true, true, false, "adopted"}, {true, true, true, "recovery_required"},
			} {
				if _, err := db.Exec("UPDATE nightly_benchmarks SET enabled=$1", tc.enabled); err != nil {
					return err
				}
				policy := selectionPolicy
				if !tc.current {
					policy = "expired"
				}
				x := execution{api: &a, cluster: cluster, lock: lock, pair: 39, journal: data{"provider_id": 28, "mutated": tc.mutated, "adoption": data{"selection_policy": policy, "benchmark_id": 12}}, report: []data{{"status": "adopted"}}}
				err := x.finish(ctx, "completed", nil)
				if tc.mutated {
					if err == nil || x.journal["adoption"] != nil || len(x.report) != 2 || x.report[0]["status"] != "adoption_failed" {
						t.Fatal(tc, x.report, err)
					}
					state, e := a.statusRow(ctx, 39)
					if e != nil || state["status"] != tc.want || state["recovery_required"] != true {
						t.Fatal(state, e)
					}
				} else if err != nil || tc.want == "" && len(x.report) != 0 || tc.want != "" && (len(x.report) != 1 || x.report[0]["status"] != tc.want) {
					t.Fatal(tc, x.report, err)
				}
			}
			return nil
		})
		return e
	})
	if !held || err != nil {
		t.Fatal(held, err)
	}
}
