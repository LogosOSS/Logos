package nightly

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
)

// A one-request replay has equal p50 and p95. Fix the two percentiles at
// insertion so the decision cannot depend on the speed of the test machine.
func replayLatencies(trial, confirmation int) string {
	return fmt.Sprintf(`CREATE FUNCTION replay_latency() RETURNS trigger AS $$
 DECLARE ms integer := (ARRAY[100,%d,%d])[NEW.id];
 BEGIN
     NEW.metrics := jsonb_set(NEW.metrics, '{request_latency_ms,successful,percentiles}',
         jsonb_build_object('p50', ms, 'p95', ms));
     RETURN NEW;
 END; $$ LANGUAGE plpgsql;
 CREATE TRIGGER timing BEFORE INSERT ON model_provider_benchmarks
 FOR EACH ROW EXECUTE FUNCTION replay_latency();`, trial, confirmation)
}

// Seed a single refinement which the simulated worker supports.
func measureOneTrial(ctx context.Context, x *execution, workload string, trial data) (roundResult, error) {
	runtime, lane, canAdopt, err := x.prepare(ctx)
	if err != nil {
		return roundResult{}, err
	}
	if !canAdopt {
		return roundResult{}, fmt.Errorf("the sole permanent lane must allow adoption")
	}
	limits, err := workerLimits(runtime, x.target.Name, str(x.journal["lane_id"]), obj(x.journal["vllm_config"]))
	if err != nil {
		return roundResult{}, err
	}
	schedule := data{"workload_id": workload}
	_, search, _, err := x.search(ctx, schedule, runtime, lane, limits)
	if err != nil {
		return roundResult{}, err
	}
	state := obj(search["state"])
	state["adaptive_baseline"], state["refinements"] = search["adaptive_baseline"], trial
	schedule["optimizer"] = state
	return x.measureRound(ctx, schedule, runtime, lane, canAdopt, 1)
}

func TestOneTrialConfirmationDecision(t *testing.T) {
	t.Setenv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME", "")
	t.Setenv("LOGOS_CALIB_ENABLED", "false")
	for _, tc := range []struct {
		name                 string
		trial, confirm, jobs int
		wantAtRelease        int32
	}{
		{"confirmed improvement", 90, 95, 3, 20},
		{"unchanged median", 100, 0, 2, 16},
		{"slower trial", 110, 0, 2, 16},
		{"improvement not repeated", 90, 105, 3, 16},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := withRecoveryExecution(t, func(ctx context.Context, x *execution) error {
				var seqs atomic.Int32
				timings := replayLatencies(tc.trial, tc.confirm)
				workload, err := baselineFixture(t, ctx, x.api, &seqs, tc.wantAtRelease, timings, nil)
				if err != nil {
					return err
				}
				trial := data{"max_num_seqs": 20}
				round, err := measureOneTrial(ctx, x, workload, trial)
				if err != nil {
					return err
				}
				if round.state != "completed" || len(x.report) != tc.jobs || len(arr(x.journal["trial_jobs"])) != 1 {
					t.Fatalf("state=%s report=%v", round.state, x.report)
				}
				kinds := []string{"baseline", "trial", "confirmation"}
				for i, row := range x.report {
					if row["kind"] != kinds[i] || row["status"] != "success" || (i > 0 && !equal(obj(row["parameters"]), trial)) {
						t.Fatalf("unexpected measurement %v", row)
					}
				}
				if tc.jobs == 3 && x.report[2]["confirms_benchmark_id"] != x.report[1]["benchmark_id"] {
					t.Fatalf("confirmation does not reference the trial: %v", x.report)
				}
				if err := x.finish(ctx, round.state, round.search); err != nil {
					return err
				}
				if seqs.Load() != 0 || x.hold.Current() {
					t.Error("lane release missing")
				}
				var jobs int
				var adopted bool
				err = x.api.DB.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM jobs), optimizer ? 'production_adoption'
     FROM nightly_benchmarks WHERE model_provider_id=$1 AND status='completed' AND recovery IS NULL`, x.pair).Scan(&jobs, &adopted)
				if err == nil && (jobs != tc.jobs || adopted != (tc.wantAtRelease == 20)) {
					t.Fatalf("jobs=%d adopted=%t report=%v", jobs, adopted, x.report)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
