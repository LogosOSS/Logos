package nightly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lib/pq"
)

// Persist rollback and the operator notification together before changing the lane again.
func (x *execution) failedAdoption(ctx context.Context, failure data) error {
	if !x.held(ctx) {
		return stopped("lease_lost")
	}
	tx, err := x.api.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	j, err := asJSON(x.journal)
	if err != nil {
		return err
	}
	r, err := asJSON(x.report)
	if err != nil {
		return err
	}
	var model int64
	var provider string
	err = tx.QueryRowContext(ctx, `UPDATE nightly_benchmarks n SET recovery=$2::jsonb,report=$3::jsonb,status='running',updated_at=now() FROM model_provider mp JOIN providers p ON p.id=mp.provider_id WHERE n.model_provider_id=$1 AND mp.id=n.model_provider_id RETURNING mp.model_id,p.name`, x.pair, j, r).Scan(&model, &provider)
	if err != nil {
		return err
	}
	event := maps.Clone(failure)
	event["model_provider_id"], event["model_id"], event["provider_name"] = x.pair, model, provider
	if err = enqueue(ctx, tx, fmt.Sprintf("nightly-adoption-failed:%d:%d", x.pair, int64(numeric(failure["benchmark_id"]))), event); err != nil {
		return err
	}
	return tx.Commit()
}

func (x *execution) settle(ctx context.Context) error {
	if x.journal == nil {
		return nil
	}
	if !x.held(ctx) {
		return stopped("lease_lost")
	}
	adoption := obj(x.journal["adoption"])
	if adoption == nil {
		return x.restore(ctx, x.journal)
	}
	x.report = slices.DeleteFunc(x.report, func(d data) bool { return d["status"] == "adopted" })
	s, err := x.api.statusRow(ctx, x.pair)
	if err != nil {
		return err
	}
	if adoption["selection_policy"] != selectionPolicy || s["enabled"] != true {
		delete(x.journal, "adoption")
		if err = x.save(ctx, "running"); err != nil {
			return err
		}
		return x.restore(ctx, x.journal)
	}
	search := obj(x.journal["search"])
	if _, present := search["baseline_key"]; present {
		workload := obj(search["workload"])
		meta := snapshot{ID: str(workload["id"]), Count: int(numeric(workload["request_count"]))}
		expected := applyOverrides(obj(x.journal["vllm_config"]), obj(adoption["parameters"]))
		var comparable bool
		comparable, err = x.checkEnvironment(ctx, s, search, baselineSettings(nil, &meta), expected)
		if err == nil && !comparable {
			search["baseline_id"] = nil
			err = errors.New("The benchmark environment changed before adoption")
		}
	}
	if err == nil {
		err = x.restore(ctx, x.journal)
	}
	if !x.held(ctx) {
		return stopped("lease_lost")
	}
	if err == nil {
		s, err = x.api.statusRow(ctx, x.pair)
		if err == nil && s["enabled"] != true {
			err = errors.New("Nightly schedule disabled during adoption")
		}
	}
	result := maps.Clone(adoption)
	if err == nil {
		result["status"] = "adopted"
		x.report = append(x.report, result)
		return nil
	}
	delete(x.journal, "adoption")
	result["status"], result["reason"] = "adoption_failed", shortReason(err)
	x.report = append(x.report, result)
	if err = x.failedAdoption(ctx, result); err != nil {
		return err
	}
	return x.restore(ctx, x.journal)
}

func (x *execution) finish(ctx context.Context, state string, search data) error {
	if !x.held(ctx) {
		return stopped("lease_lost")
	}
	if state == capacityWaiting && x.journal["adoption"] != nil {
		delete(x.journal, "adoption")
		if e := x.save(ctx, "running"); e != nil {
			return e
		}
	}
	err := x.settle(ctx)
	if err == nil && x.held(ctx) {
		resume := false
		if state == "interrupted_recovered" {
			_, e := x.api.checked(ctx, x.pair, time.Now())
			var no stopped
			if e != nil && !errors.As(e, &no) {
				err = e
			}
			resume = e == nil
		}
		if err == nil {
			err = x.api.finishRound(ctx, x.pair, state, x.report, search, nil, resume)
		}
		if err == nil {
			x.api.releaseHold(x.pair)
			return nil
		}
	}
	if err == nil {
		err = stopped("lease_lost")
	}
	if x.journal != nil && x.held(ctx) {
		x.report = append(x.report, data{"status": "recovery_required", "reason": shortReason(err)})
		return errors.Join(err, x.save(ctx, "recovery_required"))
	}
	return err
}

func (a *API) recover(ctx context.Context, cluster *sql.Conn, row schedule, rows []schedule) (bool, error) {
	const pending = "environment='model-provider-benchmark' AND status IN('pending','running')"
	return a.withPair(ctx, row.pair, func(lock *sql.Conn) error {
		x := execution{api: a, pair: row.pair, cluster: cluster, lock: lock, journal: row.recovery, report: row.report,
			target: target{Pair: row.pair, Model: row.model, Provider: int64(numeric(row.recovery["provider_id"])), Name: str(row.recovery["model"])}}
		own, e := a.pendingJobs(ctx, row.pair)
		if e != nil {
			return e
		}
		allowed := slices.Clone(own)
		for _, other := range rows {
			if other.pair == row.pair || other.recovery == nil {
				continue
			}
			acquired, e := a.withPair(ctx, other.pair, func(*sql.Conn) error { return nil })
			if e != nil {
				return e
			}
			if !acquired {
				return stopped("recovery_pending")
			}
			ids, e := a.pendingJobs(ctx, other.pair)
			if e != nil {
				return e
			}
			allowed = append(allowed, ids...)
		}
		busy, e := a.activeBenchmarks(ctx, allowed)
		if e != nil {
			return e
		}
		a.mu.Lock()
		active := len(a.jobs) > 0
		a.mu.Unlock()
		if busy || active {
			return stopped("recovery_pending")
		}
		if !x.held(ctx) {
			return stopped("lease_lost")
		}
		if len(own) > 0 {
			if _, e = lock.ExecContext(ctx, "UPDATE jobs SET request_payload=request_payload||'{\"recovery_fenced\":true}'::jsonb WHERE "+pending+" AND id=ANY($1::int[])", pq.Array(own)); e != nil {
				return e
			}
		}
		if row.recovery["mutated"] != false || row.recovery["gpu_budget"] == true || len(own) > 0 {
			if e = x.reserve(ctx); e != nil {
				return e
			}
		}
		if len(own) > 0 || row.recovery["mutated"] != false {
			ok, e := x.freshlyIdle(ctx)
			if e != nil {
				return e
			}
			if !ok {
				return stopped("recovery_pending")
			}
		}
		if !x.held(ctx) {
			return stopped("lease_lost")
		}
		if len(own) > 0 {
			if _, e = lock.ExecContext(ctx, "UPDATE jobs SET status='failed',error_message='Nightly execution interrupted; worker drained',updated_at=now() WHERE "+pending+" AND request_payload->>'recovery_fenced'='true' AND id=ANY($1::int[])", pq.Array(own)); e != nil {
				return e
			}
		}
		search := obj(row.recovery["search"])
		if sub(search, "state", "selection_policy") != selectionPolicy {
			search = nil
		}
		return x.finish(ctx, "interrupted_recovered", search)
	})
}
