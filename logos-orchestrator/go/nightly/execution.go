package nightly

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/worker"
)

type execution struct {
	api           *API
	pair          int64
	cluster, lock *sql.Conn
	target        target
	hold          *worker.BenchmarkReservation
	journal       data
	report        []data
}

func (x *execution) held(ctx context.Context) bool {
	if x.cluster == nil || x.lock == nil || ctx.Err() != nil {
		return false
	}
	// Cancelling a PostgreSQL query can discard its session and both the
	// advisory lock and the ability to restore. Bound the probe independently.
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return leaseHeld(probe, x.cluster, 0) && leaseHeld(probe, x.lock, x.pair) && ctx.Err() == nil
}
func (x *execution) save(ctx context.Context, state string) error {
	if !x.held(ctx) {
		// A cancelled lock query does not prove the lease was lost.
		// The cleanup context checks ownership again before restoring.
		if err := ctx.Err(); err != nil {
			return err
		}
		return stopped("lease_lost")
	}
	return x.api.saveJournal(ctx, x.pair, state, x.report, x.journal)
}

type refused struct{ reason, msg string }

func (r refused) Error() string { return r.msg }
func (x *execution) call(ctx context.Context, action string, p data) (data, error) {
	if x.hold == nil || !x.held(ctx) {
		return nil, stopped("lease_lost")
	}
	duration := 30 * time.Second
	if slices.Contains([]string{"add_lane", "reconfigure_lane", "delete_lane", "wake_lane"}, action) {
		duration = 15 * time.Minute
	}
	op, cancel := context.WithTimeout(ctx, duration)
	defer cancel()
	frame, e := x.hold.BoundCommand(op, action, p)
	if e != nil {
		return nil, e
	}
	if !frame.Success {
		return nil, refused{frame.Reason, frame.Error}
	}
	var body data
	if len(frame.Result) > 0 {
		e = decode(frame.Result, &body)
	}
	return body, e
}
func (x *execution) reserve(ctx context.Context) error {
	pid := int64(numeric(x.journal["provider_id"]))
	model := "*"
	if x.journal["model_scoped"] == true {
		model = str(x.journal["model"])
	}
	if pid == 0 {
		pid = x.target.Provider
		model = x.target.Name
	}
	s, e := x.api.Registry.Snapshot(pid)
	if e != nil {
		return e
	}
	x.api.rotation.mu.Lock()
	defer x.api.rotation.mu.Unlock()
	if old := x.api.rotation.holds[x.pair]; old != nil && old.Current() {
		x.hold = old
		return nil
	}
	h, e := x.api.Registry.ReserveBenchmark(pid, s.ID, model, -x.pair, nil)
	if e != nil {
		return e
	}
	if x.api.rotation.holds == nil {
		x.api.rotation.holds = map[int64]*worker.BenchmarkReservation{}
	}
	x.api.rotation.holds[x.pair] = h
	x.hold = h
	if lane := str(x.journal["lane_id"]); lane != "" && model != "*" {
		return h.Pin(lane)
	}
	return nil
}
func laneNamed(runtime data, id string) data {
	for _, v := range arr(runtime["lanes"]) {
		l := obj(v)
		if str(l["lane_id"]) == id {
			return l
		}
	}
	return nil
}
func idle(l data) bool {
	n, ok := number(l["active_requests"])
	if !ok || n != 0 {
		return false
	}
	metrics := obj(l["backend_metrics"])
	if metrics == nil && l["backend_metrics"] != nil {
		return false
	}
	for _, key := range []string{"requests_running", "queue_waiting"} {
		v := metrics[key]
		if v == nil {
			continue
		}
		if text, ok := v.(string); ok {
			count, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
			if err != nil || count != 0 {
				return false
			}
		} else if count, ok := number(v); !ok || count != 0 {
			return false
		}
	}
	return true
}
func healthyRuntime(rt data) bool {
	_, ok := rt["lanes"].([]any)
	return ok && sub(rt, "node_health", "healthy") != false
}
func (x *execution) freshlyIdle(ctx context.Context) (bool, error) {
	r, e := x.call(ctx, "get_runtime", nil)
	if e != nil {
		return false, e
	}
	return idleForRecovery(x.journal, r), nil
}

func idleForRecovery(journal, r data) bool {
	if !healthyRuntime(r) {
		return false
	}
	ids := map[string]bool{}
	if id := str(journal["lane_id"]); id != "" {
		ids[id] = true
	}
	for _, k := range []string{"removed_lanes", "slept_lanes"} {
		for _, c := range arr(journal[k]) {
			ids[configuredLane(obj(c))] = true
		}
	}
	model := recoveryModel(journal)
	for _, v := range arr(r["lanes"]) {
		l := obj(v)
		if len(ids) > 0 || model != "" {
			if !ids[str(l["lane_id"])] && (model == "" || model != str(l["model"])) {
				continue
			}
		}
		if !idle(l) {
			return false
		}
	}
	return true
}
func poll(ctx context.Context, wait time.Duration, check func() (bool, error)) error {
	deadline, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	for {
		ok, e := check()
		if e != nil || ok {
			return e
		}
		select {
		case <-deadline.Done():
			return deadline.Err()
		case <-timer.C:
		}
	}
}
func readyLane(lane, config, overrides data, exact bool) bool {
	if lane == nil || lane["model"] != config["model"] || !serving(lane) || lane["transition"] != nil || !slices.Contains([]string{"awake", "unsupported"}, str(lane["sleep_state"])) || !idle(lane) {
		return false
	}
	if exact {
		return sameJSON(lane["lane_config"], config)
	}
	return sameJSON(sub(lane, "lane_config", "vllm_config"), overrides)
}
func (x *execution) waitLane(ctx context.Context, id string, match func(data) bool) error {
	return poll(ctx, 15*time.Minute, func() (bool, error) {
		r, e := x.call(ctx, "get_lanes", nil)
		if e != nil {
			return false, e
		}
		lanes, err := recoveryInventory(r)
		if err != nil {
			return false, err
		}
		return match(lanes[id]), nil
	})
}

// During a rolling upgrade the worker can still return a Python KeyError.
func isMissing(err error, lane string) bool {
	if err == nil {
		return false
	}
	return err.Error() == fmt.Sprintf("lane %q not found", lane) || strings.Contains(err.Error(), "Lane '"+lane+"' not found")
}

func reassignedLane(err error, expected string) bool {
	var reply refused
	return expected != "" && errors.As(err, &reply) &&
		(reply.reason == "nightly_lane_identity_mismatch" || reply.reason == "nightly_lane_identity")
}

func (x *execution) restoreLane(ctx context.Context, journal data, force bool) error {
	id, model := str(journal["lane_id"]), recoveryModel(journal)
	config := maps.Clone(obj(journal["lane_config"]))
	if config == nil || id == "" || model == "" || str(config["model"]) != model {
		return errors.New("incomplete original lane configuration")
	}
	vllm := obj(journal["vllm_config"])
	if vllm == nil {
		vllm = data{}
	}
	if adoption := obj(journal["adoption"]); adoption != nil {
		vllm = applyOverrides(vllm, obj(adoption["parameters"]))
		config["vllm_config"] = vllm
	}
	r, e := x.call(ctx, "get_lanes", nil)
	if e != nil {
		return e
	}
	lanes, e := recoveryInventory(r)
	if e != nil {
		return e
	}
	lane := lanes[id]
	if lane != nil && lane["model"] != model {
		return fmt.Errorf("lane %s now serves a different model", id)
	}
	isBudget := journal["gpu_budget"] == true
	if !force && (isBudget || journal["adoption"] != nil) && readyLane(lane, config, vllm, false) {
		return nil
	}
	action := "reconfigure_lane"
	params := data{"lane_id": id, "updates": data{"vllm_config": vllm}, "require_idle": false, "force_restart": true}
	if lane == nil {
		action = "add_lane"
		params = maps.Clone(config)
		if isBudget && journal["adoption"] == nil && journal["required_mib_by_gpu"] != nil {
			params["nightly_restore_mib_by_gpu"] = journal["required_mib_by_gpu"]
		}
	}
	if isBudget {
		params["nightly_gpu_budget"] = true
	}
	out, e := x.call(ctx, action, params)
	if e != nil {
		return e
	}
	if !sameJSON(sub(out, "lane_config", "vllm_config"), vllm) || lane != nil && out["restarted"] != true {
		return errors.New("worker did not confirm the production configuration")
	}
	return x.waitLane(ctx, id, func(l data) bool { return readyLane(l, config, vllm, false) })
}
func (x *execution) restoreOther(ctx context.Context, config data, slept bool) error {
	id := configuredLane(config)
	if id == "" || str(config["model"]) == "" {
		return errors.New("incomplete original lane configuration")
	}
	if slept {
		lane, e := x.call(ctx, "reconfigure_lane", data{"lane_id": id, "updates": data{}, "require_idle": true})
		if isMissing(e, id) {
			return x.restoreOther(ctx, config, false)
		}
		if e != nil {
			return e
		}
		if lane["lane_id"] != id || lane["model"] != config["model"] || !sameJSON(lane["lane_config"], config) {
			return fmt.Errorf("static lane %s no longer has its original configuration", id)
		}
		if lane["sleep_state"] == "sleeping" || lane["runtime_state"] == "sleeping" {
			if _, e = x.call(ctx, "wake_lane", data{"lane_id": id}); e != nil {
				return e
			}
		}
	} else {
		lane, e := x.call(ctx, "add_lane", config)
		if e != nil {
			r, probe := x.call(ctx, "get_lanes", nil)
			if probe != nil {
				return e
			}
			lanes, err := recoveryInventory(r)
			if err != nil {
				return err
			}
			lane = lanes[id]
			if lane == nil {
				return e
			}
		}
		if lane["model"] != config["model"] || lane["lane_id"] != id || obj(lane["lane_config"]) == nil {
			return fmt.Errorf("worker returned a different lane while restoring %s", id)
		}
		if !sameJSON(lane["lane_config"], config) {
			if _, e = x.call(ctx, "reconfigure_lane", data{"lane_id": id, "updates": config, "require_idle": true, "force_restart": true}); e != nil {
				return e
			}
		}
	}
	return x.waitLane(ctx, id, func(l data) bool { return readyLane(l, config, nil, true) })
}

// Older worker-wide journals can describe only displaced lanes. Validate the
// lists before sending commands so a malformed entry cannot be skipped.
func validateRestoreLanes(j data) error {
	needsModel := j["model_scoped"] == true || j["temporary_lane"] == true ||
		j["benchmark_lane_mutated"] != false && j["mutated"] != false
	if needsModel && recoveryModel(j) == "" {
		return errors.New("missing or inconsistent model for lane restoration")
	}
	displaced := false
	for _, key := range []string{"slept_lanes", "removed_lanes"} {
		lanes, ok := j[key].([]any)
		if !ok && j[key] != nil {
			return errors.New("invalid displaced lane list in the recovery journal")
		}
		for _, v := range lanes {
			config := obj(v)
			if strings.TrimSpace(str(config["model"])) == "" {
				return errors.New("incomplete original lane configuration")
			}
			if _, ok := config["lane_id"].(string); !ok && config["lane_id"] != nil {
				return errors.New("invalid displaced lane ID")
			}
			displaced = true
		}
	}
	displacedOnly := displaced && j["benchmark_lane_mutated"] == false &&
		j["model_scoped"] != true && j["temporary_lane"] != true && j["gpu_budget"] != true
	if strings.TrimSpace(str(j["lane_id"])) == "" && !displacedOnly {
		return errors.New("missing lane for restoration")
	}
	return nil
}

func (x *execution) restore(ctx context.Context, j data) error {
	mutated := j["mutated"] != false
	budget := j["gpu_budget"] == true
	if !mutated && !budget {
		return nil
	}
	pid := int64(numeric(j["provider_id"]))
	snapshot, e := x.api.Registry.Snapshot(pid)
	if e != nil || !snapshot.HasStatus || sub(runtimeData(snapshot), "node_health", "healthy") == false || x.api.Registry.IsCordoned(pid) || slices.Contains(x.api.Registry.CalibratingProviders(), pid) {
		return errors.New("Worker is offline, calibrating or cordoned; restoration is pending")
	}
	if e := validateRestoreLanes(j); e != nil {
		return e
	}
	id := str(j["lane_id"])
	if mutated && j["temporary_lane"] == true {
		model := recoveryModel(j)
		p := data{"lane_id": id, "expected_model": model}
		_, e := x.call(ctx, "delete_lane", p)
		if e != nil && !isMissing(e, id) && !reassignedLane(e, model) {
			return e
		}
		if e = x.waitLane(ctx, id, func(l data) bool {
			return l == nil || l["model"] != nil && l["model"] != model
		}); e != nil {
			return e
		}
	} else if mutated && j["benchmark_lane_mutated"] != false {
		// A timed-out lifecycle command may still complete after a matching status snapshot.
		if e := x.restoreLane(ctx, j, j["p95_recheck_in_flight"] == true); e != nil {
			return e
		}
	}
	for _, k := range []string{"slept_lanes", "removed_lanes"} {
		for _, v := range arr(j[k]) {
			if e := x.restoreOther(ctx, obj(v), k == "slept_lanes"); e != nil {
				return e
			}
		}
	}
	if budget {
		_, e := x.call(ctx, "release_nightly_gpu_budget", data{"lane_id": id})
		return e
	}
	return nil
}
func (x *execution) prepare(ctx context.Context) (data, data, bool, error) {
	if !x.held(ctx) {
		return nil, nil, false, stopped("lease_lost")
	}
	pid, model := x.target.Provider, x.target.Name
	if e := x.reserve(ctx); e != nil {
		return nil, nil, false, e
	}
	// Before the first journal write there is no recovery record to release this
	// local reservation if a lease disappears during the inventory read.
	journaled := false
	defer func() {
		if !journaled {
			x.api.rotation.mu.Lock()
			if x.api.rotation.holds[x.pair] == x.hold {
				delete(x.api.rotation.holds, x.pair)
			}
			x.api.rotation.mu.Unlock()
			x.hold.Release()
		}
	}()
	r, e := x.call(ctx, "get_runtime", nil)
	if e != nil {
		return nil, nil, false, e
	}
	if !healthyRuntime(r) {
		return nil, nil, false, errors.New("could not confirm the worker's existing lanes")
	}
	locks, e := x.api.lockIDs(ctx, pid)
	if e != nil {
		return nil, nil, false, e
	}
	if locks["*"] {
		return nil, nil, false, busy("The selected worker is locked")
	}
	lane := selectedLane(r, model, locks)
	temporary := lane == nil
	var config data
	var id string
	if temporary {
		config, e = x.api.temporaryLane(ctx, x.target, r)
		if e != nil {
			return nil, nil, false, e
		}
		id = str(config["lane_id"])
	} else {
		config = obj(lane["lane_config"])
		id = str(lane["lane_id"])
	}
	if config == nil || id == "" {
		return nil, nil, false, errors.New("no usable lane configuration")
	}
	vllm := obj(config["vllm_config"])
	if vllm == nil {
		vllm = data{}
	}
	x.journal = data{"provider_id": pid, "model": model, "lane_id": id, "vllm_config": vllm, "lane_config": config, "model_scoped": true, "mutated": false, "benchmark_lane_mutated": false}
	if temporary {
		x.journal["temporary_lane"] = true
	}
	if e = x.save(ctx, "preparing"); e != nil {
		return nil, nil, false, e
	}
	journaled = true
	if e = poll(ctx, 15*time.Minute, func() (bool, error) {
		if _, e := x.api.checked(ctx, x.pair, time.Now()); e != nil {
			return false, e
		}
		selectCtx, stop := context.WithTimeout(ctx, 500*time.Millisecond)
		defer stop()
		if e := x.hold.WaitDrained(selectCtx); e != nil {
			if errors.Is(e, context.DeadlineExceeded) {
				return false, nil
			}
			return false, e
		}
		return x.freshlyIdle(ctx)
	}); e != nil {
		return nil, nil, false, e
	}
	count := 0
	for _, v := range arr(r["lanes"]) {
		l := obj(v)
		if l["model"] == model {
			count++
			if l["transition"] != nil || l["runtime_state"] == "starting" {
				return nil, nil, false, errors.New("worker lanes are still changing")
			}
		}
	}
	if _, e = x.api.checked(ctx, x.pair, time.Now()); e != nil {
		return nil, nil, false, e
	}
	if e = x.hold.Pin(id); e != nil {
		return nil, nil, false, e
	}
	x.journal["gpu_budget"] = true
	x.journal["mutated"] = temporary
	if e = x.save(ctx, "preparing"); e != nil {
		return nil, nil, false, e
	}
	if temporary {
		release, err := x.hold.HoldTemporaryLoad()
		if errors.Is(err, worker.ErrBenchmarkBusy) {
			return nil, nil, false, refused{"nightly_gpu_budget", "Another worker load still holds the available host memory"}
		}
		if err != nil {
			return nil, nil, false, err
		}
		defer release()
		r, e = x.call(ctx, "get_runtime", nil)
		if e != nil {
			return nil, nil, false, e
		}
		if !healthyRuntime(r) {
			return nil, nil, false, errors.New("worker cannot confirm current host memory")
		}
		if !temporaryFits(r, model) {
			return nil, nil, false, refused{"nightly_gpu_budget", "Worker lacks host memory to safely load the benchmark model " + model}
		}
		params := maps.Clone(config)
		params["nightly_gpu_budget"] = true
		reply, e := x.call(ctx, "add_lane", params)
		if e != nil {
			return nil, nil, false, e
		}
		actual := obj(reply["lane_config"])
		if reply["lane_id"] != id || reply["model"] != model || actual["vllm"] != true {
			return nil, nil, false, errors.New("worker did not confirm the temporary benchmark lane")
		}
		x.journal["lane_config"] = actual
		x.journal["vllm_config"] = actual["vllm_config"]
		if e = x.waitLane(ctx, id, func(l data) bool { return readyLane(l, actual, obj(actual["vllm_config"]), false) }); e != nil {
			return nil, nil, false, e
		}
		r, e = x.call(ctx, "get_runtime", nil)
		if e != nil {
			return nil, nil, false, e
		}
		lane = laneNamed(r, id)
	} else {
		reply, e := x.call(ctx, "check_nightly_gpu_budget", data{"lane_id": id})
		if e != nil {
			return nil, nil, false, e
		}
		required := obj(reply["required_mib_by_gpu"])
		if len(required) == 0 {
			return nil, nil, false, errors.New("worker did not report the original lane's GPU budget")
		}
		x.journal["required_mib_by_gpu"] = required
	}
	if e = x.save(ctx, "running"); e != nil {
		return nil, nil, false, e
	}
	return r, lane, !temporary && count == 1, nil
}
func equal(a, b data) bool { return reflect.DeepEqual(a, b) || sameJSON(a, b) }
