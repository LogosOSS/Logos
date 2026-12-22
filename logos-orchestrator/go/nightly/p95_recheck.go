package nightly

import (
	"context"
	"errors"
	"strings"
	"time"
)

// A diagnostic replay is allowed only if the p95 increase was the sole reason
// for rejection. The acceptance threshold for ordinary trials stays unchanged.
func borderlineP95(candidate, base measurement) bool {
	before, after := base.latency("p95"), candidate.latency("p95")
	if before <= 0 || after <= before || after > 1.05*before {
		return false
	}
	issues := compare(candidate, base, false, false).issues
	return len(issues) == 1 && issues[0] == p95Increase(before, after)
}

func samePlacement(search, journal, runtime data) bool {
	lane := laneNamed(runtime, str(journal["lane_id"]))
	return str(search["worker_session"]) != "" && strings.TrimSpace(str(search["recheck_devices"])) != "" &&
		lane != nil && lane["model"] == journal["model"] && sameJSON(lane["occupied_gpu_devices"], search["recheck_devices"])
}

func canRecheck(search, journal data, limit int, remaining, seconds float64) bool {
	known := str(search["baseline_key"]) != "" || str(search["worker_session"]) != "" && strings.TrimSpace(str(search["recheck_devices"])) != ""
	return known && journal["p95_recheck_for"] == nil && journal["adoption"] == nil &&
		limit-len(arr(journal["trial_jobs"])) >= 2 && seconds > 0 && remaining > 3*seconds
}

type p95Recheck struct {
	search              data
	original, candidate measurement
	baseline            runSettings
	params              data
	seconds             float64
}

// Reserve one observed measurement duration for restoration. An unfinished
// diagnostic ends this round, with a forced restart in the recovery journal.
func (x *execution) recheckP95(ctx context.Context, p p95Recheck, limit int) (bool, error) {
	remaining, err := x.remaining(ctx)
	if err != nil {
		return false, err
	}
	if !canRecheck(p.search, x.journal, limit, remaining.Seconds(), p.seconds) {
		return true, nil
	}
	evidence := p.evidence()
	x.journal["p95_recheck_for"] = p.candidate.ID
	x.journal["p95_recheck_in_flight"] = true
	if err = x.save(ctx, "running"); err != nil {
		return false, err
	}
	if err = saveRecheck(ctx, x.api.DB, x.pair, evidence); err != nil {
		return false, err
	}

	observed := time.Duration(p.seconds * float64(time.Second))
	replay, stop := context.WithTimeout(ctx, min(3*observed, remaining-observed))
	defer stop()
	err = x.repeatPair(replay, p, evidence)
	if evidence["status"] == "completed" {
		delete(x.journal, "p95_recheck_in_flight")
	} else {
		evidence["status"] = "partial"
		var reason stopped
		switch {
		case errors.Is(replay.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
			evidence["reason"] = "Diagnostic time budget expired"
			err = nil
		case errors.As(err, &reason):
			evidence["reason"] = reason.Error()
		case evidence["reason"] == nil:
			evidence["reason"] = "Diagnostic measurement interrupted"
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return evidence["status"] == "completed", errors.Join(err, saveRecheck(cleanup, x.api.DB, x.pair, evidence))
}

func (x *execution) verifyReplay(ctx context.Context, p p95Recheck, expected data) error {
	if !x.held(ctx) {
		return stopped("lease_lost")
	}
	s, err := x.api.checked(ctx, x.pair, time.Now())
	if err != nil {
		return err
	}
	same, err := x.matchesEnvironment(ctx, s, p.search, p.baseline, expected, true)
	if err != nil {
		return err
	}
	if !same {
		p.search["baseline_id"] = nil
		return stopped("interrupted_recovered")
	}
	return nil
}

func (x *execution) repeatPair(ctx context.Context, p p95Recheck, evidence data) error {
	original := obj(x.journal["vllm_config"])
	expected := applyOverrides(original, p.params)
	var base measurement
	for i, role := range []string{"baseline", "candidate"} {
		if wait, err := x.api.benchmarksMustWait(ctx, true); err != nil {
			return err
		} else if wait {
			evidence["reason"] = "Calibration is waiting"
			return nil
		}
		remaining, err := x.remaining(ctx)
		if err != nil {
			return err
		}
		if remaining.Seconds() <= float64(3-i)*p.seconds {
			evidence["reason"] = "Insufficient time to finish and restore the worker"
			return nil
		}
		settings := p.baseline
		if role == "baseline" {
			// Empty overrides keep the live configuration. Restore A before measuring A again.
			if err = x.verifyReplay(ctx, p, expected); err != nil {
				return err
			}
			if err = x.restoreLane(ctx, x.journal, false); err != nil {
				return err
			}
			expected = original
		} else {
			settings.Overrides = p.params
		}
		if err = x.verifyReplay(ctx, p, expected); err != nil {
			return err
		}
		capture := &p95Capture{role: role, evidence: evidence}
		req := runRequest{runSettings: settings, Pair: x.pair, recheck: capture}
		id, done, err := x.api.submitBenchmark(ctx, req, "p95_recheck_"+role, x.hold, original)
		if err != nil {
			return err
		}
		x.journal["last_job_id"] = id
		x.journal["trial_jobs"] = append(arr(x.journal["trial_jobs"]), id)
		evidence["repeat_"+role] = data{"job_id": id}
		if err = x.waitForJob(ctx, id, done); err != nil {
			return err
		}
		expected = applyOverrides(original, settings.Overrides)
		if err = x.verifyReplay(ctx, p, expected); err != nil {
			return err
		}
		if !p.observe(evidence, role, capture.result, base) {
			return nil
		}
		if role == "baseline" {
			base = capture.result
			if err = saveRecheck(ctx, x.api.DB, x.pair, evidence); err != nil {
				return err
			}
		}
	}
	return nil
}
