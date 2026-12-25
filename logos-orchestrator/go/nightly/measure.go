package nightly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"
)

var errNoMeasurement = errors.New("No measurement was recorded")

func (x *execution) jobResult(ctx context.Context, id int64) (int64, error) {
	var measurement sql.NullInt64
	var state string
	var info, reason sql.NullString
	e := x.api.DB.QueryRowContext(ctx, `SELECT status,(result_payload->>'benchmark_id')::int,error_message,result_payload->'failure'->>'reason_code' FROM jobs WHERE id=$1 AND environment='model-provider-benchmark'`, id).Scan(&state, &measurement, &info, &reason)
	if e != nil {
		return 0, e
	}
	if state != "success" || measurement.Int64 <= 0 {
		if reason.String == "nightly_gpu_budget" {
			return 0, refused{reason.String, info.String}
		}
		if info.Valid {
			return 0, errors.New(info.String)
		}
		if state == "success" {
			return 0, errNoMeasurement
		}
		return 0, errors.New("benchmark did not complete")
	}
	return measurement.Int64, nil
}
func (x *execution) awaitJob(ctx context.Context, id int64, done <-chan struct{}) (int64, error) {
	if e := x.waitForJob(ctx, id, done); e != nil {
		return 0, e
	}
	return x.jobResult(ctx, id)
}

func (x *execution) waitForJob(ctx context.Context, id int64, done <-chan struct{}) error {
	started := time.Now()
	cutoffChecked := false
	t := time.NewTicker(time.Second)
	defer t.Stop()
	cancel := func() {
		x.api.mu.Lock()
		if job := x.api.jobs[id]; job != nil {
			job.cancel()
		}
		x.api.mu.Unlock()
		<-done
	}
	for {
		select {
		case <-ctx.Done():
			cancel()
			return ctx.Err()
		case <-done:
			return ctx.Err()
		case <-t.C:
			if err := x.checkRunningJob(ctx, id, started, time.Now(), &cutoffChecked); err != nil {
				cancel()
				return err
			}
		}
	}
}

func (x *execution) checkRunningJob(ctx context.Context, id int64, started, now time.Time, cutoffChecked *bool) error {
	completed, total, last, measuring := x.api.manualProgress(id)
	state, err := x.api.statusRow(ctx, x.pair)
	if err != nil {
		return err
	}
	switch {
	case !x.held(ctx):
		return stopped("lease_lost")
	case state["enabled"] != true || numeric(state["window_revision"]) != numeric(state["last_run_window_revision"]):
		return stopped("disabled")
	case !measuring && now.Sub(started) >= 15*time.Minute:
		return stopped("preparation_timeout")
	case measuring && now.Sub(last) >= 5*time.Minute:
		return stopped("stalled")
	case *cutoffChecked:
		return nil
	}
	w, err := x.api.readWindow(ctx)
	if err != nil {
		return err
	}
	start, end, err := w.bounds(now)
	if err != nil {
		return err
	}
	if now.Before(start) || !now.Before(end) || start.Format(time.DateOnly) != str(state["last_run_date"]) {
		*cutoffChecked = true
		if !measuring || completed*2 < total {
			return stopped("window_closed_below_half")
		}
	}
	return nil
}
func (x *execution) remaining(ctx context.Context) (time.Duration, error) {
	w, e := x.api.readWindow(ctx)
	if e != nil {
		return 0, e
	}
	_, end, e := w.bounds(time.Now())
	return time.Until(end), e
}
func (x *execution) trial(ctx context.Context, s, search data, meta *snapshot, base measurement, baseline, params, expected data, kind, source string, index, limit int, confirm int64) (measurement, error) {
	original := obj(x.journal["vllm_config"])
	settings := baselineSettings(nil, meta)
	settings.Overrides = params
	d := data{"configuration": index + 1, "kind": kind, "selection_source": source, "parameters": params}
	if base.ID > 0 {
		d["baseline_id"] = base.ID
	}
	if confirm > 0 {
		d["confirms_benchmark_id"] = confirm
	}
	for attempt := 1; attempt <= 2; attempt++ {
		if _, e := x.api.checked(ctx, x.pair, time.Now()); e != nil {
			return measurement{}, e
		}
		if pending, e := x.api.benchmarksMustWait(ctx, true); e != nil {
			return measurement{}, e
		} else if pending {
			return measurement{}, stopped("calibration_pending")
		}
		snapshot, e := x.api.Registry.Snapshot(x.target.Provider)
		if e != nil || !snapshot.HasStatus || sub(runtimeData(snapshot), "node_health", "healthy") == false {
			return measurement{}, errors.New("worker is no longer healthy")
		}
		if index == 0 && attempt == 1 && x.journal["benchmark_lane_mutated"] == true {
			if e = x.restoreLane(ctx, x.journal, false); e != nil {
				return measurement{}, e
			}
			expected = original
		}
		comparable, e := x.checkEnvironment(ctx, s, search, settings, expected)
		if e != nil {
			return measurement{}, e
		}
		if !comparable {
			search["baseline_id"] = nil
			return measurement{}, stopped("interrupted_recovered")
		}
		x.journal["mutated"], x.journal["benchmark_lane_mutated"] = true, true
		if e = x.save(ctx, "running"); e != nil {
			return measurement{}, e
		}
		started := time.Now()
		id, done, e := x.api.submitBenchmark(ctx, runRequest{runSettings: settings, Pair: x.pair}, kind, x.hold, original)
		if e == nil {
			x.journal["last_job_id"] = id
			if kind == "trial" {
				ids := arr(x.journal["trial_jobs"])
				x.journal["trial_jobs"] = append(ids, id)
			}
			var result int64
			result, e = x.awaitJob(ctx, id, done)
			if index == 0 && errors.Is(e, errNoMeasurement) {
				e = errors.New("No baseline measurement was recorded")
			}
			d["job_id"] = id
			if e == nil {
				m, e := x.api.measurement(ctx, x.pair, result)
				if e != nil {
					return m, e
				}
				{
					after := original
					if len(params) > 0 {
						after = applyOverrides(original, params)
					}
					consistent, e := x.checkEnvironment(ctx, s, search, settings, after)
					if e != nil {
						return m, e
					}
					if search != nil && index == 0 && consistent {
						search["measurement_seconds"] = time.Since(started).Seconds()
						if search["reference_id"] == nil {
							search["reference_id"] = result
						}
					}
					measureSearch := search
					if !consistent {
						measureSearch = maps.Clone(search)
						measureSearch["series_key"], measureSearch["baseline_key"] = nil, nil
					}
					ref := base.ID
					if index == 0 {
						ref = result
					}
					if e = x.api.recordComparison(ctx, result, ref, params, baseline, measureSearch, source, confirm); e != nil {
						return m, e
					}
					m, e = x.api.measurement(ctx, x.pair, result)
					if e != nil {
						return m, e
					}
					if !consistent {
						search["baseline_id"] = nil
						d["status"] = "interrupted"
						d["reason"] = "The benchmark environment changed during measurement."
						x.report = append(x.report, d)
						return m, stopped("interrupted_recovered")
					}
				}
				d["status"], d["benchmark_id"], d["attempt"] = "success", result, attempt
				if index == 0 {
					var issues []string
					if !m.complete() {
						issues = append(issues, "A complete successful request measurement is missing")
					}
					if search != nil {
						issues = compare(m, m, false, false).issues
					} else {
						issues = append(issues, latencyIssues(m, m)...)
					}
					if len(issues) > 0 {
						d["status"] = "failed"
						d["reason"] = issues[0]
					} else if search != nil {
						search["baseline_id"] = result
					}
				}
				x.report = append(x.report, d)
				if e = x.save(ctx, "running"); e != nil {
					return m, e
				}
				return m, nil
			}
		}
		// A stopped scheduler cannot save through its cancelled context.
		// Let runPair recheck both leases and restore before resuming the block.
		if err := ctx.Err(); err != nil {
			return measurement{}, err
		}
		var denied refused
		if errors.As(e, &denied) && denied.reason == "nightly_gpu_budget" {
			return measurement{}, denied
		}
		var stop stopped
		if errors.As(e, &stop) {
			d["attempt"], d["status"] = attempt, string(stop)
			x.report = append(x.report, maps.Clone(d))
			if err := x.save(ctx, "running"); err != nil {
				return measurement{}, err
			}
			if stop != "stalled" || attempt == 2 || kind == "trial" && len(arr(x.journal["trial_jobs"])) >= limit {
				return measurement{}, e
			}
			if err := x.restoreLane(ctx, x.journal, true); err != nil {
				return measurement{}, err
			}
			expected = original
		} else {
			d["status"] = "failed"
			if e != nil {
				d["reason"] = shortReason(e)
			}
			x.report = append(x.report, d)
			return measurement{}, x.save(ctx, "running")
		}
	}
	return measurement{}, stopped("stalled")
}
func shortReason(err error) string {
	msg := []rune(err.Error())
	return string(msg[:min(1000, len(msg))])
}

type roundResult struct {
	state     string
	exhausted bool
	seconds   float64
	search    data
}

// A midpoint can refine an unsuccessful change only until the first
// eligible trial. From then on the search starts from the incumbent.
func (x *execution) nextTrial(ctx context.Context, search, limits, incumbent data, attempted, history []data, remaining time.Duration) (data, string) {
	if incumbent == nil {
		if params := nextRefinement(search, attempted, limits); params != nil {
			return params, "refinement"
		}
	}
	opts := candidates(tuning(limits), incumbent, attempted, limits, obj(limits["nightly_vllm_choices"]))
	if len(opts) == 0 {
		return nil, ""
	}
	if n := x.api.choose(ctx, x.target.Provider, opts, history, limits, remaining); n >= 0 {
		return opts[n], "agent"
	}
	return opts[0], "rule"
}

func (x *execution) measureRound(ctx context.Context, s, r, l data, canAdopt bool, limit int) (roundResult, error) {
	res := roundResult{state: "completed"}
	limits, e := workerLimits(r, x.target.Name, str(x.journal["lane_id"]), obj(x.journal["vllm_config"]))
	if e != nil {
		return res, e
	}
	meta, search, attempted, e := x.search(ctx, s, r, l, limits)
	if e != nil {
		return res, e
	}
	res.search = search
	baseline := obj(limits["current"])
	settings := baselineSettings(nil, meta)
	expected := obj(sub(l, "lane_config", "vllm_config"))
	var base, leading measurement
	var incumbent data
	var history []data

	startIndex := 0
	if search != nil {
		old := int64(numeric(search["baseline_id"]))
		search["baseline_id"] = nil
		if old > 0 {
			cached, e := x.api.measurement(ctx, x.pair, old)
			if e != nil {
				return res, e
			}
			if reusable(cached, search, settings, baseline) {
				base = cached
				search["baseline_id"] = old
				res.seconds = positive(sub(base.Configuration, "nightly", "measurement_seconds"))
				startIndex = 1
				history = append(history, observationFor(cached, data{}, "success", true, true))
			}
		}
	}
	for index := startIndex; index <= limit+1; index++ {
		if pending, e := x.api.benchmarksMustWait(ctx, true); e != nil {
			return res, e
		} else if pending {
			res.state = "calibration_pending"
			break
		}
		remaining, e := x.remaining(ctx)
		if e != nil {
			return res, e
		}
		confirming := search != nil && canAdopt && leading.ID > 0 && (index > limit || remaining.Seconds() <= 2*res.seconds || len(arr(x.journal["trial_jobs"])) >= limit)
		kind, source := "baseline", "baseline"
		params := data{}
		var prevID int64
		if index > 0 {
			if remaining <= 0 {
				return res, stopped("window_closed")
			}
			if confirming {
				kind, source, params, prevID = "confirmation", "confirmation", incumbent, leading.ID
			} else {
				if index > limit || len(arr(x.journal["trial_jobs"])) >= limit {
					break
				}
				if search != nil && canAdopt && remaining.Seconds() <= 2*res.seconds {
					break
				}
				params, source = x.nextTrial(ctx, search, limits, incumbent, attempted, history, remaining)
				if params == nil {
					res.exhausted = true
					if search == nil || !canAdopt || leading.ID == 0 {
						break
					}
					confirming = true
					kind, source, params, prevID = "confirmation", "confirmation", incumbent, leading.ID
				} else {
					kind = "trial"
				}
			}
		}
		if !confirming {
			attempted = append(attempted, params)
		}
		began := time.Now()
		m, e := x.trial(ctx, s, search, meta, base, baseline, params, expected, kind, source, index, limit, prevID)
		if e != nil {
			return res, e
		}
		res.seconds = max(res.seconds, time.Since(began).Seconds())
		success := len(x.report) > 0 && x.report[len(x.report)-1]["status"] == "success"

		if index == 0 {
			if !success {
				res.state = "failed"
				break
			}
			base = m
		}
		admitted := success && isEligible(m, base, search != nil)
		if index > 0 && admitted && (leading.ID == 0 || m.latency("p50") < leading.latency("p50")) && !confirming {
			leading, incumbent = m, params
		}
		if success {
			expected = applyOverrides(obj(x.journal["vllm_config"]), params)
		}
		observation := observationFor(m, params, str(x.report[len(x.report)-1]["status"]), index == 0, index == 0 || admitted)
		history = append(history, observation)
		if search != nil && kind == "trial" && success && !admitted && borderlineP95(m, base) {
			observation["p95_near_miss"] = true
			addMidpoint(search, tuning(limits), params)
			if leading.ID == 0 {
				check := p95Recheck{search: search, original: base, candidate: m, baseline: settings, params: params, seconds: res.seconds}
				complete, err := x.recheckP95(ctx, check, limit)
				if err != nil {
					return res, err
				}
				if !complete {
					res.exhausted = true
					break
				}
			}
		}
		if confirming {
			if adopted := qualifiedAdoption(base, leading, m, search); adopted != nil {
				if e := validateWorkerOverrides(obj(adopted["parameters"]), limits, true); e != nil {
					return res, e
				}
				x.journal["adoption"] = adopted
			}
			break
		}
	}
	return res, x.save(ctx, "running")
}
func observationFor(m measurement, params data, state string, baseline, eligible bool) data {
	return data{"parameters": params, "status": state, "eligible": eligible, "baseline": baseline, "median_latency_ms": optional(m.latency("p50")), "p95_latency_ms": optional(m.latency("p95")), "throughput": optional(m.rate())}
}
func (x *execution) run(ctx context.Context) (string, data, error) {
	s, e := x.api.checked(ctx, x.pair, time.Now())
	if e != nil {
		return "", nil, e
	}
	if numeric(sub(s, "optimizer", "nightly_session", "trials_used")) >= numeric(sub(s, "optimizer", "nightly_session", "trial_budget")) {
		return "completed", nil, nil
	}
	r, l, adopt, e := x.prepare(ctx)
	if e != nil {
		return "", nil, e
	}
	for {
		s, e = x.api.checked(ctx, x.pair, time.Now())
		if e != nil {
			return "", nil, e
		}
		session := obj(sub(s, "optimizer", "nightly_session"))
		if previous := session["p95_recheck_for"]; previous != nil {
			x.journal["p95_recheck_for"] = previous
		}
		remaining := int(numeric(session["trial_budget"]) - numeric(session["trials_used"]))
		if remaining <= 0 {
			return "completed", nil, nil
		}
		res, e := x.measureRound(ctx, s, r, l, adopt, min(4, remaining))
		if e != nil {
			return "", res.search, e
		}
		if res.state != "completed" {
			return res.state, res.search, nil
		}
		if _, e = x.api.checked(ctx, x.pair, time.Now()); e != nil {
			return "", res.search, e
		}
		used := len(arr(x.journal["trial_jobs"]))
		duration, e := x.remaining(ctx)
		if e != nil {
			return "", res.search, e
		}
		nextCost := res.seconds
		if adopt && res.search != nil {
			nextCost *= 2
		}
		successTrial := slices.ContainsFunc(x.report, func(r data) bool { return r["status"] == "success" && r["kind"] == "trial" })
		if res.exhausted || used == 0 || used >= remaining || !successTrial || duration.Seconds() <= nextCost {
			return "completed", res.search, nil
		}
		if x.journal["adoption"] != nil {
			return "continuing", res.search, nil
		}
		if pending, e := x.api.benchmarksMustWait(ctx, true); e != nil {
			return "", res.search, e
		} else if pending {
			return "calibration_pending", res.search, nil
		}
		j := maps.Clone(x.journal)
		for _, k := range []string{"trial_jobs", "last_job_id", "search"} {
			delete(j, k)
		}
		if e = x.api.finishRound(ctx, x.pair, "running", x.report, res.search, j, false); e != nil {
			return "", nil, e
		}
		x.journal = j
		x.report = nil
		r, e = x.call(ctx, "get_runtime", nil)
		if e != nil {
			return "", nil, e
		}
		l = laneNamed(r, str(j["lane_id"]))
		adopt = x.journal["temporary_lane"] != true && len(slices.DeleteFunc(slices.Clone(arr(r["lanes"])), func(v any) bool { return obj(v)["model"] != x.target.Name })) == 1
		if l == nil || !serving(l) || l["model"] != x.target.Name || !healthyRuntime(r) {
			return "", nil, fmt.Errorf("the reserved benchmark lane is no longer ready")
		}
	}
}
