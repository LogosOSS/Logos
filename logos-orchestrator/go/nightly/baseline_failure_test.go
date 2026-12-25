package nightly

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
)

// A failed baseline must end the round before a variant can touch production.
func TestBaselineFailureRestoresBeforeReleasingReservation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure string
		reason  string
	}{
		{"submission", `CREATE FUNCTION refuse_submission() RETURNS trigger AS $$ BEGIN
     RAISE EXCEPTION 'Baseline measurement failed'; END; $$ LANGUAGE plpgsql;
     CREATE TRIGGER refuse BEFORE INSERT ON jobs FOR EACH ROW EXECUTE FUNCTION refuse_submission()`, "Baseline measurement failed"},
		{"missing measurement", `CREATE FUNCTION omit_result() RETURNS trigger AS $$ BEGIN
     NEW.result_payload = NEW.result_payload - 'benchmark_id'; RETURN NEW; END; $$ LANGUAGE plpgsql;
     CREATE TRIGGER omit BEFORE UPDATE ON jobs FOR EACH ROW WHEN (NEW.status='success') EXECUTE FUNCTION omit_result()`, "No baseline measurement was recorded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "")
			t.Setenv("LOGOS_CALIB_ENABLED", "false")
			err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
				var seqs atomic.Int32
				workload, err := baselineFixture(t, ctx, x.api, &seqs, 16, tc.failure, nil)
				if err != nil {
					return err
				}
				x.journal = data{"provider_id": 28, "model": "demo", "model_scoped": true, "lane_id": "warm", "gpu_budget": true, "lane_config": recheckLane(16)["lane_config"], "vllm_config": data{"max_num_seqs": 16}}
				if err := x.reserve(ctx); err != nil {
					return err
				}
				snap, err := x.api.Registry.Snapshot(28)
				if err != nil {
					return err
				}
				live := runtimeData(snap)
				res, err := x.measureRound(ctx, data{"workload_id": workload}, live, laneNamed(live, "warm"), true, 4)
				if err != nil {
					return err
				}
				if len(x.report) != 1 {
					t.Fatal("expected a single attempted baseline", x.report)
				}
				if res.state != "failed" || x.report[0]["kind"] != "baseline" || x.report[0]["status"] != "failed" || !strings.Contains(str(x.report[0]["reason"]), tc.reason) {
					t.Errorf("wrong outcome %s, report %v", res.state, x.report)
				}
				if err = x.finish(ctx, res.state, res.search); err != nil {
					return err
				}
				if seqs.Load() != 0 || x.hold.Current() {
					t.Error("budget or reservation leaked")
				}
				var restored bool
				// A refused INSERT rolls back its row, but still consumes a sequence value.
				err = x.api.DB.QueryRowContext(ctx, `SELECT status='failed' AND recovery IS NULL
					AND jsonb_array_length(report)=1 AND report->0->>'status'='failed'
					AND report->0->>'reason'=$1 AND (SELECT last_value=1 AND is_called FROM jobs_id_seq)
					FROM nightly_benchmarks WHERE model_provider_id=39`, x.report[0]["reason"]).Scan(&restored)
				if err == nil && !restored {
					t.Error("failed baseline did not end the round")
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func baselineFixture(t *testing.T, ctx context.Context, a *API, seqs *atomic.Int32, wantAtRelease int32, setup string, onMeasurement func(), siblings ...data) (string, error) {
	t.Helper()
	if _, err := a.DB.ExecContext(ctx, `ALTER TABLE providers ADD base_url text, ADD api_key text;
    ALTER TABLE model_provider ADD endpoint text,ADD api_key text;
    CREATE TABLE maintenance_calibration(provider_id int);
    CREATE TABLE maintenance_benchmark(job_id int,provider_id int);
    CREATE TABLE jobs(id serial primary key,status text,environment text,request_payload jsonb,result_payload jsonb,error_message text,created_at timestamptz default now(),updated_at timestamptz default now());
    CREATE TABLE model_provider_benchmarks(id serial primary key,model_provider_id int,configuration jsonb,dataset text,sample_size int,metrics jsonb,recorded_at timestamptz);
    UPDATE nightly_benchmarks SET recovery='{}';`+setup); err != nil {
		return "", err
	}
	a.Registry.ColdGuards = calibrationGuard(true)
	a.Secret = "fixture"
	seqs.Store(16)
	recheckWorker(t, ctx, a.Registry, seqs, wantAtRelease, siblings...)
	return replayWorkload(t, ctx, a, onMeasurement).ID, nil
}
