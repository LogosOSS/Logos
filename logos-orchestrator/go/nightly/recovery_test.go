package nightly

import (
	"context"
	"database/sql"
	"errors"
	"testing"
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
