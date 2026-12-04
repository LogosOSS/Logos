package nightly

import (
	"context"
	"testing"
	"time"
)

func TestNightlyDateClaimBudgetAndIdempotentCompletionOutbox(t *testing.T) {
	db := isolatedDB(t)
	a := API{DB: db}
	ctx := context.Background()
	t.Setenv("LOGOS_NIGHTLY_MAX_PAIRS", "1")
	_, e := db.Exec(`ALTER TABLE providers ADD name text;UPDATE providers SET name='Fixture';CREATE TABLE benchmark_completion_events(event_id text PRIMARY KEY,payload jsonb);
 CREATE TABLE jobs(id int primary key,environment text,status text,request_payload jsonb);
 CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
 UPDATE nightly_benchmarks SET enabled=true;INSERT INTO nightly_benchmarks(model_provider_id,enabled) VALUES(40,true)`)
	if e != nil {
		t.Fatal(e)
	}
	w, e := a.readWindow(ctx)
	if e != nil {
		t.Fatal(e)
	}
	day := "2026-04-04"
	ok, e := a.claim(ctx, w, day, 39, 28, []int64{39, 40})
	if !ok || e != nil {
		t.Fatal(ok, e)
	}
	ok, e = a.claim(ctx, w, day, 40, 28, []int64{39, 40})
	if ok || e != nil {
		t.Fatal("exceeded shared quota", ok, e)
	}
	dummy := w
	dummy.Start = "00:00"
	ok, e = a.claim(ctx, dummy, day, 39, 28, []int64{39, 40})
	if ok || e != nil {
		t.Fatal("stale window", ok, e)
	}
	if _, e = db.Exec(`INSERT INTO jobs VALUES(991,'model-provider-benchmark','running','{"nightly":true,"model_provider_id":39,"serving_overrides":{"max_num_seqs":8,"other":"do not persist"}}');`); e != nil {
		t.Fatal(e)
	}
	if active, e := a.activeBenchmarks(ctx, nil); e != nil || !active {
		t.Fatal(active, e)
	}
	if active, e := a.activeBenchmarks(ctx, []int64{991}); e != nil || active {
		t.Fatal(active, e)
	}
	if ids, e := a.pendingJobs(ctx, 39); e != nil || len(ids) != 1 {
		t.Fatal(ids, e)
	}
	if e = a.saveJournal(ctx, 39, "running", nil, data{"model": "demo", "provider_id": 28, "last_job_id": 991, "trial_jobs": []int64{991}, "trial_start_key": "stable"}); e != nil {
		t.Fatal(e)
	}
	report := []data{{"kind": "trial", "job_id": 991, "status": "success", "parameters": data{"max_num_seqs": 8}}}
	if e = a.finishRound(ctx, 39, "completed", report, nil, nil, nil, false); e != nil {
		t.Fatal(e)
	}
	var matches bool
	if e = db.QueryRow(`SELECT recovery IS NULL AND (optimizer->'nightly_session'->>'trials_used')='1' AND (optimizer->'nightly_session'->>'trial_budget')='6' AND (optimizer->'nightly_session'->'default_dataset_trials'->'parameters')='[{"max_num_seqs":8}]'::jsonb FROM nightly_benchmarks WHERE model_provider_id=39`).Scan(&matches); e != nil || !matches {
		t.Fatal(matches, e)
	}
	if e = a.finishRound(ctx, 39, "completed", report, nil, nil, nil, false); e != nil {
		t.Fatal(e)
	}
	var n int
	if e = db.QueryRow("SELECT count(*) FROM benchmark_completion_events WHERE event_id='nightly:39:2026-04-04:4' AND payload->>'successful_configurations'='1'").Scan(&n); e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if _, e = a.checked(ctx, 39, time.Now()); e == nil {
		t.Fatal("continued in another window")
	}
}
