package nightly

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/worker"
)

const clusterLockID = 125500301

type rotationState struct {
	probed map[int64]observation
	mu     sync.Mutex
	holds  map[int64]*worker.BenchmarkReservation
}

func (a *API) releaseHold(pair int64) {
	a.rotation.mu.Lock()
	h := a.rotation.holds[pair]
	delete(a.rotation.holds, pair)
	a.rotation.mu.Unlock()
	if h != nil {
		h.Release()
	}
	if a.Registry != nil {
		a.Registry.SetBenchmarkJournal(pair, worker.JournalHold{})
	}
}

// A lock belongs to a single PostgreSQL session. Returning a connection with an
// uncertain unlock to the shared pool would let the next claimant inherit it.
func (a *API) withAdvisory(ctx context.Context, acquire, release string, args []any, fn func(*sql.Conn) error) (bool, error) {
	conn, err := a.DB.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var held bool
	if err = conn.QueryRowContext(ctx, acquire, args...).Scan(&held); err != nil || !held {
		return false, err
	}
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		var unlocked bool
		if e := conn.QueryRowContext(clean, release, args...).Scan(&unlocked); e != nil || !unlocked {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return true, fn(conn)
}
func (a *API) withCluster(ctx context.Context, shared bool, fn func(*sql.Conn) error) (bool, error) {
	acquire, release := "SELECT pg_try_advisory_lock($1::bigint)", "SELECT pg_advisory_unlock($1::bigint)"
	if shared {
		acquire, release = "SELECT pg_try_advisory_lock_shared($1::bigint)", "SELECT pg_advisory_unlock_shared($1::bigint)"
	}
	return a.withAdvisory(ctx, acquire, release, []any{clusterLockID}, fn)
}
func (a *API) withPair(ctx context.Context, pair int64, fn func(*sql.Conn) error) (bool, error) {
	return a.withAdvisory(ctx, "SELECT pg_try_advisory_lock($1::int,$2::int)", "SELECT pg_advisory_unlock($1::int,$2::int)", []any{clusterLockID, pair}, fn)
}
func leaseHeld(ctx context.Context, conn *sql.Conn, pair int64) bool {
	var held bool
	class, obj, subID := int64(0), int64(clusterLockID), 1
	if pair != 0 {
		class, obj, subID = clusterLockID, pair, 2
	}
	e := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM pg_locks WHERE locktype='advisory' AND pid=pg_backend_pid() AND classid=$1::oid AND objid=$2::oid AND objsubid=$3 AND granted)`, class, obj, subID).Scan(&held)
	return e == nil && held
}
func journalJob(ctx context.Context, tx *sql.Tx, pair, job int64, kind string) error {
	res, e := tx.ExecContext(ctx, `UPDATE nightly_benchmarks SET recovery=jsonb_set(CASE WHEN $2='trial'
 THEN jsonb_set(recovery,'{trial_jobs}',COALESCE(recovery->'trial_jobs','[]'::jsonb)||to_jsonb($3::integer))
 ELSE recovery END,'{last_job_id}',to_jsonb($3::integer))
 WHERE model_provider_id=$1 AND enabled AND recovery IS NOT NULL AND status='running' AND window_revision=last_run_window_revision`, pair, kind, job)
	if e != nil {
		return e
	}
	count, e := res.RowsAffected()
	if e == nil && count != 1 {
		return errors.New("the scheduled benchmark no longer owns its maintenance window")
	}
	return e
}

type maintenanceError struct {
	code    int
	message string
}

func (e maintenanceError) Error() string { return e.message }
func busy(s string) error                { return maintenanceError{409, s} }
func configuredLane(m data) string {
	name := str(m["lane_id"])
	if name == "" {
		name = str(m["model"])
	}
	return strings.NewReplacer("/", "_", ":", "_").Replace(name)
}
func originalLanes(journal, runtime data) error {
	rows, ok := runtime["lanes"].([]any)
	if !ok {
		return busy("The worker cannot confirm its lane inventory")
	}
	lanes := map[string]data{}
	for _, v := range rows {
		lane := obj(v)
		if str(lane["lane_id"]) == "" {
			return busy("The worker cannot confirm its lane inventory")
		}
		lanes[str(lane["lane_id"])] = lane
	}
	original := lanes[str(journal["lane_id"])]
	if temp, _ := journal["temporary_lane"].(bool); temp {
		if original != nil {
			return busy("The temporary benchmark lane is still present on the worker")
		}
	} else if original == nil {
		return busy("The recovered lane is not loaded on the worker")
	} else if !reflect.DeepEqual(sub(original, "lane_config", "vllm_config"), journal["vllm_config"]) {
		return busy("The lane does not run its original settings yet")
	}
	for _, key := range []string{"removed_lanes", "slept_lanes"} {
		list, ok := journal[key].([]any)
		if !ok && journal[key] != nil {
			return busy("The recovery journal has an invalid original lane")
		}
		for _, v := range list {
			config := obj(v)
			lane := lanes[configuredLane(config)]
			if config == nil || lane == nil || !reflect.DeepEqual(lane["lane_config"], config) || !slices.Contains([]string{"loaded", "running"}, str(lane["runtime_state"])) || !slices.Contains([]string{"awake", "unsupported"}, str(lane["sleep_state"])) || lane["transition"] != nil {
				return busy("An original lane has not returned with its original settings")
			}
		}
	}
	return nil
}
func (a *API) command(ctx context.Context, pid int64, action string, params data) (data, error) {
	if a.Registry == nil {
		return nil, errors.New("worker unavailable")
	}
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	frame, err := a.Registry.Command(limited, pid, action, params)
	if err != nil {
		return nil, err
	}
	var obj data
	if !frame.Success {
		return nil, errors.New("worker refused command")
	}
	if len(frame.Result) > 0 {
		if err = decode(frame.Result, &obj); err != nil {
			return nil, err
		}
	}
	return obj, nil
}
func (a *API) releaseJournal(ctx context.Context, pair int64, force bool) error {
	locked, err := a.withCluster(ctx, false, func(cluster *sql.Conn) error {
		acquired, err := a.withPair(ctx, pair, func(lock *sql.Conn) error {
			var blob []byte
			if e := lock.QueryRowContext(ctx, "SELECT recovery FROM nightly_benchmarks WHERE model_provider_id=$1 AND recovery IS NOT NULL", pair).Scan(&blob); errors.Is(e, sql.ErrNoRows) {
				return maintenanceError{404, "No nightly recovery is pending for this deployment"}
			} else if e != nil {
				return e
			}
			var journal data
			if e := decode(blob, &journal); e != nil {
				return e
			}
			provider, _ := whole(journal["provider_id"])
			rows, e := lock.QueryContext(ctx, `SELECT id FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'nightly'='true' AND request_payload->>'model_provider_id'=$1`, strconv.FormatInt(pair, 10))
			if e != nil {
				return e
			}
			for rows.Next() {
				var id int64
				if e := rows.Scan(&id); e != nil {
					rows.Close()
					return e
				}
				if a.activeManualJob(id) {
					rows.Close()
					return busy("A benchmark of this recovery is still running")
				}
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
			if mutated, ok := journal["mutated"].(bool); !force && (!ok || mutated) {
				runtime, e := a.command(ctx, provider, "get_lanes", nil)
				if e != nil {
					return busy("The worker cannot confirm the original settings (" + e.Error() + ")")
				}
				if e = originalLanes(journal, runtime); e != nil {
					return e
				}
			}
			if !leaseHeld(ctx, cluster, 0) || !leaseHeld(ctx, lock, pair) {
				return busy("Maintenance command is still in progress")
			}
			// Fence before asking the worker to release GPUs. Lost acknowledgements leave a
			// persistent journal that the same operator can safely retry after a restart.
			_, e = lock.ExecContext(ctx, `UPDATE jobs SET request_payload=request_payload||'{"recovery_fenced":true}'::jsonb,status='failed',error_message='Nightly execution interrupted; worker drained',updated_at=now()
 WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'nightly'='true' AND request_payload->>'model_provider_id'=$1`, strconv.FormatInt(pair, 10))
			if e != nil {
				return e
			}
			if budget, ok := journal["gpu_budget"].(bool); budget || !ok && journal["gpu_budget"] != nil {
				if _, e = a.command(ctx, provider, "release_nightly_gpu_budget", data{"lane_id": journal["lane_id"]}); e != nil {
					return busy("The worker has not confirmed release of the benchmark GPUs")
				}
			}
			if !leaseHeld(ctx, cluster, 0) || !leaseHeld(ctx, lock, pair) {
				return busy("Maintenance command is still in progress")
			}
			result, e := lock.ExecContext(ctx, `UPDATE nightly_benchmarks SET recovery=NULL,status='interrupted_recovered',updated_at=now() WHERE model_provider_id=$1 AND recovery=$2::jsonb`, pair, string(blob))
			if e != nil {
				return e
			}
			count, e := result.RowsAffected()
			if e != nil {
				return e
			}
			if count != 1 {
				return busy("The recovery journal changed")
			}
			a.releaseHold(pair)
			return nil
		})
		if err == nil && !acquired {
			return busy("A recovery is running right now")
		}
		return err
	})
	if err == nil && !locked {
		return busy("Maintenance command is still in progress")
	}
	return err
}
func (a *API) releaseRecovery(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Pair  int64 `json:"model_provider_id"`
		Force bool  `json:"force"`
	}
	if !receive(w, r, &request) {
		return
	}
	if request.Pair <= 0 {
		fail(w, 422, "Invalid model/provider pair")
		return
	}
	err := a.releaseJournal(r.Context(), request.Pair, request.Force)
	if err != nil {
		var m maintenanceError
		if errors.As(err, &m) {
			fail(w, m.code, m.message)
		} else {
			fail(w, 503, "Maintenance coordination is unavailable")
		}
		return
	}
	msg := "Nightly recovery released; the worker runs its original settings"
	if request.Force {
		msg = "Nightly recovery released without confirming the original settings"
	}
	reply(w, 200, data{"released": true, "forced": request.Force, "model_provider_id": request.Pair, "message": msg})
}
