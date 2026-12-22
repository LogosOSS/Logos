package nightly

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

func p95Run(id int64, median, tail, seq int) measurement {
	return measurement{ID: id, SampleSize: 1, Configuration: data{
		"workload": data{"id": "frozen"}, "serving": data{"max_num_seqs": seq},
		"nightly": data{"baseline_id": 1, "series_key": "series", "selection_policy": selectionPolicy},
	}, Metrics: data{
		"request_totals":     data{"total": 1, "successful": 1, "errored": 0, "incomplete": 0},
		"request_latency_ms": data{"successful": data{"percentiles": data{"p50": median, "p95": tail}}},
		"replay_samples":     []any{data{"source_log_id": 8, "output_tokens": 4, "finish_reason": "stop"}},
	}}
}

func TestP95RequiresBothTrialCreditsStableIdentityAndTimeToRestore(t *testing.T) {
	pinned := data{"worker_session": "session", "recheck_devices": "0"}
	for i, c := range []struct {
		search, journal data
		left            float64
		want            bool
	}{
		{pinned, data{"trial_jobs": []any{4}}, 301, true},
		{pinned, data{"trial_jobs": []any{4}}, 300, false},
		{pinned, data{"trial_jobs": []any{4, 5}}, 301, false},
		{pinned, data{"p95_recheck_for": 42}, 301, false},
		{pinned, data{"adoption": data{}}, 301, false},
		{data{"worker_session": "session"}, data{}, 301, false},
		{data{"worker_session": "session", "recheck_devices": " "}, data{}, 301, false},
		{data{"baseline_key": "known"}, data{}, 301, true},
	} {
		if got := canRecheck(c.search, c.journal, 3, c.left, 100); got != c.want {
			t.Errorf("case %d: allowed %v, want %v", i, got, c.want)
		}
	}
}

func TestP95MidpointOnlyForAnUntriedSafeBatchingChange(t *testing.T) {
	search := data{}
	current := data{"max_num_seqs": 16, "max_num_batched_tokens": 64}
	limits := data{"gpu_count": 1, "current": current}
	for _, params := range []data{{}, {"max_num_seqs": 17}, {"max_num_seqs": 20, "max_num_batched_tokens": 80}, {"max_num_seqs": "20"}, {"max_num_seqs": 0}, {"kv_cache_dtype": "fp8"}} {
		addMidpoint(search, current, params)
		if nextRefinement(search, nil, limits) != nil {
			t.Fatalf("invalid refinement for %v", params)
		}
	}
	addMidpoint(search, current, data{"max_num_seqs": 20})
	mid := nextRefinement(search, nil, limits)
	if !equal(mid, data{"max_num_seqs": 18}) {
		t.Fatal(mid)
	}
	if nextRefinement(search, []data{mid}, limits) != nil || len(pendingRefinements(search, []data{mid})) > 0 {
		t.Fatal("retried midpoint")
	}
	addMidpoint(search, current, data{"max_num_seqs": 150})
	if nextRefinement(search, nil, limits) != nil {
		t.Fatal("exceeded batched token limit")
	}
}

func TestP95DiagnosticBandCannotAdmitOrPromoteACandidate(t *testing.T) {
	base := p95Run(1, 500, 1000, 16)
	for _, tc := range []struct {
		median, tail int
		want         bool
	}{
		{450, 1000, false}, {450, 1001, true}, {450, 1050, true}, {450, 1051, false}, {500, 1040, false}, {0, 1040, false},
	} {
		m := p95Run(2, tc.median, tc.tail, 20)
		if borderlineP95(m, base) != tc.want || tc.want && isEligible(m, base, true) {
			t.Error(tc)
		}
	}
	candidate := p95Run(2, 450, 1040, 20)
	obj(arr(candidate.Metrics["replay_samples"])[0])["finish_reason"] = "length"
	if borderlineP95(candidate, base) {
		t.Fatal("diagnostics accepted a quality regression")
	}
}

func TestP95RepeatEvidenceIncludesBothArmsWithoutChangingTheOriginal(t *testing.T) {
	for _, qualityLoss := range []bool{false, true} {
		p := p95Recheck{search: data{"workload_id": "frozen", "series_key": "series"}, original: p95Run(1, 500, 1000, 16), candidate: p95Run(2, 450, 1040, 20)}
		evidence := p.evidence()
		base, candidate := p95Run(3, 520, 1020, 16), p95Run(4, 440, 1010, 20)
		if qualityLoss {
			obj(arr(candidate.Metrics["replay_samples"])[0])["finish_reason"] = "length"
		}
		if !p.observe(evidence, "baseline", base, measurement{}) || !p.observe(evidence, "candidate", candidate, base) {
			t.Fatal(evidence)
		}
		if evidence["status"] != "completed" || evidence["repeat_passed"] != !qualityLoss || evidence["baseline_median_spread_ms"] != 20.0 || evidence["baseline_median_spread_percent"] != 4.0 || evidence["baseline_p95_spread_ms"] != 20.0 || evidence["baseline_p95_spread_percent"] != 2.0 {
			t.Fatal(evidence)
		}
		if sub(evidence, "repeat_baseline", "job_id") != int64(3) || sub(evidence, "repeat_candidate", "job_id") != int64(4) || isEligible(p.candidate, p.original, true) {
			t.Fatal(evidence)
		}
		issues := evidence["repeat_issues"].([]string)
		if !qualityLoss && len(issues) != 0 || qualityLoss && !slices.Equal(issues, []string{"1 answers have a different or incomplete finish reason"}) {
			t.Fatal(issues)
		}
	}
}

func TestP95RepeatRequiresUnchangedServingWorkloadAndPlacement(t *testing.T) {
	p := p95Recheck{search: data{"workload_id": "frozen", "series_key": "series", "worker_session": "session", "recheck_devices": "0"}, original: p95Run(1, 500, 1000, 16), candidate: p95Run(2, 450, 1040, 20)}
	for _, change := range []func(*measurement){
		func(m *measurement) { m.SampleSize = 3 },
		func(m *measurement) { m.Configuration["workload"] = data{"id": "another"} },
		func(m *measurement) { m.Configuration["workload"] = data{"id": "frozen", "coding_checks": []any{1}} },
		func(m *measurement) { m.Configuration["serving"] = data{"max_num_seqs": 17} },
		func(m *measurement) { delete(m.Metrics, "request_latency_ms") },
		func(m *measurement) { delete(m.Metrics, "replay_samples") },
	} {
		repeat := p95Run(3, 520, 1020, 16)
		change(&repeat)
		evidence := p.evidence()
		if p.observe(evidence, "baseline", repeat, measurement{}) || evidence["repeat_candidate"] != nil || evidence["repeat_passed"] != nil || evidence["reason"] == nil {
			t.Fatal(evidence)
		}
	}
	journal := data{"lane_id": "warm", "model": "demo"}
	lane := data{"lane_id": "warm", "model": "demo", "occupied_gpu_devices": "0"}
	r := data{"lanes": []any{lane}}
	if !samePlacement(p.search, journal, r) {
		t.Fatal("rejected pinned lane")
	}
	lane["occupied_gpu_devices"] = "1"
	if samePlacement(p.search, journal, r) {
		t.Fatal("GPU changed")
	}
}

func TestP95DeadlineCancelsAndJoinsTheChild(t *testing.T) {
	child, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	job := &manualJob{done: done, cancel: cancel, recheck: &p95Capture{role: "baseline"}}
	x := execution{api: &API{manualState: manualState{jobs: map[int64]*manualJob{7: job}}}}
	go func() { <-child.Done(); close(done) }()
	ctx, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()
	if err := x.waitForJob(ctx, 7, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("returned before job cleanup")
	}
}

func TestP95JobAdmissionAndCaptureAreTransactionalAndDoNotRank(t *testing.T) {
	db := isolatedDB(t)
	ctx := t.Context()
	a := API{DB: db}
	if _, err := db.Exec(`CREATE TABLE model_provider_benchmarks(id int primary key,model_provider_id int,configuration jsonb);
        INSERT INTO model_provider_benchmarks VALUES(2,39,'{"nightly":{"p95_recheck":{"status":"started"}}}');
        CREATE TABLE jobs(id int primary key,status text,environment text,request_payload jsonb,result_payload jsonb,error_message text,updated_at timestamptz);
        INSERT INTO jobs VALUES(3,'running','model-provider-benchmark','{}',NULL,NULL,now());
        UPDATE nightly_benchmarks SET enabled=true,recovery='{}',status='running',last_run_window_revision=window_revision`); err != nil {
		t.Fatal(err)
	}
	evidence := data{"candidate_id": 2, "status": "started"}
	capture := &p95Capture{role: "baseline", evidence: evidence}
	admit := func(pair int64) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err = journalJob(ctx, tx, 39, 3, "p95_recheck_baseline"); err != nil {
			return err
		}
		if err = capture.recordJob(ctx, tx, pair, 3); err != nil {
			return err
		}
		return tx.Commit()
	}
	if err := admit(40); err == nil {
		t.Fatal("recorded evidence for an unrelated pair")
	}
	check := func(sql string) {
		t.Helper()
		var ok bool
		if err := db.QueryRow(sql).Scan(&ok); err != nil || !ok {
			t.Fatal(sql, err)
		}
	}
	check("SELECT recovery='{}'::jsonb FROM nightly_benchmarks")
	if err := admit(39); err != nil {
		t.Fatal(err)
	}
	check("SELECT recovery->'trial_jobs'='[3]'::jsonb AND recovery->>'last_job_id'='3' FROM nightly_benchmarks")
	check("SELECT configuration#>>'{nightly,p95_recheck,repeat_baseline,job_id}'='3' FROM model_provider_benchmarks")
	run := p95Run(3, 520, 1020, 16)
	result := benchmarkResult{job: 3, samples: 1, configuration: run.Configuration, metrics: run.Metrics}
	if err := a.persistMeasurement(ctx, &manualJob{recheck: capture}, result, nil, true); err != nil {
		t.Fatal(err)
	}
	check("SELECT status='success' AND NOT result_payload ? 'benchmark_id' FROM jobs")
	check("SELECT count(*)=1 FROM model_provider_benchmarks")
	if capture.result.ID != 3 || capture.result.latency("p95") != 1020 {
		t.Fatal(capture.result)
	}
	evidence["status"] = "completed"
	if err := saveRecheck(ctx, db, 39, evidence); err != nil {
		t.Fatal(err)
	}
	evidence["status"] = "partial"
	if err := saveRecheck(ctx, db, 39, evidence); err == nil {
		t.Fatal("overwrote terminal evidence")
	}
}
