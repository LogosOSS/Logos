package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"time"
)

// A worker restart discards its lane runtimes. Spring owns the lock revision;
// only restore_lanes is updated by the planner, under the same row lock as an unload.
type lockRevision struct {
	revision int64
	held     bool
}

type restoreLock struct {
	id       string
	revision int64
	record   map[string]map[string]any
}
type restoreWork struct {
	next                     *restoreWork
	id, model, command, lock string
	revision                 int64
	config                   map[string]any
}
type restoreStore interface {
	captureLocked(context.Context, int64, []coldLane, map[string]time.Time) (*restoreWork, *lockSnapshot, error)
	restoreStillHeld(context.Context, int64, *restoreWork) (bool, error)
	settleRestoreSleep(context.Context, int64, *restoreWork) error
}

func heldFor(holds []LaneHold, model, lane string) bool {
	return slices.ContainsFunc(holds, func(h LaneHold) bool { return !h.ModelScoped || h.Model == "" || h.Model == model || h.Lane == lane })
}
func isUnloading(entry map[string]any) bool {
	switch v := entry["unloading"].(type) {
	case float64:
		return true
	case []any:
		return len(v) > 0
	}
	return false
}
func recordedModel(entry map[string]any) string {
	conf, _ := entry["lane_config"].(map[string]any)
	model, _ := conf["model"].(string)
	return model
}
func restoreIDs(entry map[string]any) []int {
	conf, _ := entry["lane_config"].(map[string]any)
	// Saved configurations have no measured occupancy. A CUDA remapping can
	// make any GPU overlap with the lane being restored.
	raw, _ := conf["gpu_devices"].(string)
	lane := coldLane{Config: conf, GPUs: raw}
	ids, _ := lane.gpuIDs()
	return ids
}
func restoreOverlap(one, two []int) bool {
	return one == nil || two == nil || slices.ContainsFunc(one, func(i int) bool { return slices.Contains(two, i) })
}
func prepareLocked(locks []restoreLock, lanes []coldLane, holds []LaneHold, retry map[string]time.Time, now time.Time) *restoreWork {
	// Marks apply across both the worker-wide record and the lane-specific one.
	present := make(map[string]coldLane, len(lanes))
	unloading := map[string]bool{}
	for _, l := range lanes {
		present[l.ID] = l
	}
	for _, lock := range locks {
		for id, entry := range lock.record {
			if isUnloading(entry) {
				unloading[id] = true
			}
		}
	}
	// A worker-wide lock preserves sleepers. Collect only individually
	// locked copies for a wake, after any required restore has run.
	workerLocked := slices.ContainsFunc(locks, func(l restoreLock) bool { return l.id == "*" })
	var wakes *restoreWork
	var unsettled [][]int
	for _, lock := range locks {
		for id, entry := range lock.record {
			_, exists := present[id]
			if unloading[id] && !exists || !isUnloading(entry) && recordedModel(entry) == "" {
				delete(lock.record, id)
			}
		}
		for _, l := range lanes {
			if l.ID == "" || lock.id != "*" && lock.id != l.ID || unloading[l.ID] || l.Transition != "" || l.State == "stopped" || l.State == "error" || l.State == "cold" {
				continue
			}
			model, _ := l.Config["model"].(string)
			if model == "" || heldFor(holds, model, l.ID) {
				continue
			}
			params := maps.Clone(l.Config)
			params["lane_id"] = l.ID
			asleep := l.Sleep == "sleeping" || l.State == "sleeping"
			obs := map[string]any{"lane_config": params, "sleeping": asleep}
			if lock.id == "*" && lock.record[l.ID]["resleep"] == true && !asleep {
				obs["sleeping"], obs["resleep"] = true, true
			}
			lock.record[l.ID] = obs
			if !workerLocked && asleep && !now.Before(retry[l.ID]) {
				wakes = &restoreWork{next: wakes, id: l.ID, model: model, command: "wake_lane", lock: lock.id, revision: lock.revision, config: params}
			}
		}
		if lock.id == "*" {
			for id, entry := range lock.record {
				_, exists := present[id]
				if entry["sleeping"] == true && (!exists || entry["resleep"] == true) && !unloading[id] && !now.Before(retry[id]) {
					unsettled = append(unsettled, restoreIDs(entry))
				}
			}
		}
	}
	for _, stage := range []string{"resleep", "sleeper", "awake"} {
		for _, lock := range locks {
			for _, id := range slices.Sorted(maps.Keys(lock.record)) {
				entry := lock.record[id]
				model := recordedModel(entry)
				if model == "" || unloading[id] || heldFor(holds, model, id) || now.Before(retry[id]) {
					continue
				}
				l, exists := present[id]
				cfg := entry["lane_config"].(map[string]any)
				job := &restoreWork{id: id, model: model, lock: lock.id, revision: lock.revision, config: cfg}
				if stage == "resleep" {
					if lock.id == "*" && entry["resleep"] == true && exists && l.Transition == "" && (l.State == "loaded" || l.State == "running") {
						job.command = "sleep_lane"
						return job
					}
					continue
				}
				sleeper := lock.id == "*" && entry["sleeping"] == true
				if exists || (stage == "sleeper") != sleeper {
					continue
				}
				if !sleeper && slices.ContainsFunc(unsettled, func(ids []int) bool { return restoreOverlap(restoreIDs(entry), ids) }) {
					continue
				}
				if sleeper {
					entry["resleep"] = true
				}
				job.command = "add_lane"
				return job
			}
		}
	}
	return wakes
}

type lockSnapshot struct {
	held      []restoreLock
	before    [][]byte
	revisions map[string]lockRevision
}

func readLockSnapshot(ctx context.Context, tx *sql.Tx, id int64) (*lockSnapshot, error) {
	// Keep the existing row-lock order for restore records. Unlocked rows
	// carry revision tombstones only and never need a write lock.
	rows, e := tx.QueryContext(ctx, `WITH held AS (
 SELECT lane_id,revision,restore_lanes FROM lane_locks WHERE provider_id=$1 AND locked ORDER BY lane_id FOR UPDATE
)
SELECT lane_id,revision,true,coalesce(restore_lanes,'{}'::jsonb) FROM held
UNION ALL
SELECT lane_id,revision,false,NULL::jsonb FROM lane_locks WHERE provider_id=$1 AND NOT locked
ORDER BY lane_id`, id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	state := &lockSnapshot{revisions: map[string]lockRevision{}}
	for rows.Next() {
		var l restoreLock
		var raw []byte
		var held bool
		if e = rows.Scan(&l.id, &l.revision, &held, &raw); e != nil {
			return nil, e
		}
		state.revisions[l.id] = lockRevision{l.revision, held}
		if !held {
			continue
		}
		var entries map[string]json.RawMessage
		if e = json.Unmarshal(raw, &entries); e != nil {
			return nil, e
		}
		l.record = map[string]map[string]any{}
		for key, b := range entries {
			var entry map[string]any
			if json.Unmarshal(b, &entry) == nil && entry != nil {
				l.record[key] = entry
			}
		}
		state.held = append(state.held, l)
		state.before = append(state.before, raw)
	}
	return state, rows.Err()
}

func (p Postgres) captureLocked(ctx context.Context, id int64, lanes []coldLane, retry map[string]time.Time) (*restoreWork, *lockSnapshot, error) {
	tx, e := p.DB.BeginTx(ctx, nil)
	if e != nil {
		return nil, nil, e
	}
	defer tx.Rollback()
	snapshot, e := readLockSnapshot(ctx, tx, id)
	if e != nil {
		return nil, nil, e
	}
	if len(snapshot.held) == 0 {
		return nil, snapshot, nil
	}
	holds, e := readLaneHolds(ctx, tx, id)
	if e != nil {
		return nil, nil, e
	}
	job := prepareLocked(snapshot.held, lanes, holds, retry, time.Now())
	for i, l := range snapshot.held {
		var old map[string]any
		if e = json.Unmarshal(snapshot.before[i], &old); e != nil {
			return nil, nil, e
		}
		b, e := json.Marshal(l.record)
		if e != nil {
			return nil, nil, e
		}
		var next map[string]any
		if e = json.Unmarshal(b, &next); e != nil {
			return nil, nil, e
		}
		if reflect.DeepEqual(old, next) {
			continue
		}
		if _, e = tx.ExecContext(ctx, `UPDATE lane_locks SET restore_lanes=$3::jsonb WHERE provider_id=$1 AND lane_id=$2`, id, l.id, string(b)); e != nil {
			return nil, nil, e
		}
	}
	if e = tx.Commit(); e != nil {
		return nil, nil, e
	}
	return job, snapshot, nil
}

func (p Postgres) restoreStillHeld(ctx context.Context, id int64, job *restoreWork) (bool, error) {
	b, e := json.Marshal(job.config)
	if e != nil {
		return false, e
	}
	var ok bool
	e = p.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT FROM lane_locks WHERE provider_id=$1 AND lane_id=$2 AND locked AND revision=$3
 AND (restore_lanes->$4::text)->'lane_config'=$5::jsonb AND (NOT $6 OR (restore_lanes->$4::text)->>'resleep'='true'))
 AND NOT EXISTS (SELECT FROM lane_locks WHERE provider_id=$1 AND locked AND
 ((restore_lanes->$4::text) ? 'unloading' OR ($9 AND lane_id='*')))
 AND NOT EXISTS (SELECT FROM nightly_benchmarks WHERE recovery->>'provider_id'=$7 AND
 (coalesce(recovery->>'model_scoped','false')!='true' OR coalesce(recovery->>'model','') IN ('',$8) OR recovery->>'lane_id'=$4::text))`, id, job.lock, job.revision, job.id, string(b), job.command == "sleep_lane", fmt.Sprint(id), job.model, job.command == "wake_lane").Scan(&ok)
	return ok, e
}

// A worker lock restores a sleeper with one sleep attempt. Clear the durable
// intent only after a definite outcome, preserving newer revisions and unloads.
func (p Postgres) settleRestoreSleep(ctx context.Context, id int64, job *restoreWork) error {
	_, e := p.DB.ExecContext(ctx, `UPDATE lane_locks SET restore_lanes=restore_lanes #- ARRAY[$3::text,'resleep']
 WHERE provider_id=$1 AND lane_id='*' AND locked AND revision=$2 AND (restore_lanes->$3::text)->>'resleep'='true'
 AND NOT ((restore_lanes->$3::text) ? 'unloading')`, id, job.revision, job.id)
	return e
}

// A push can arrive while a database read is in flight. Under the registry
// mutex, merge both sources per lane without replacing a newer revision.
func (s *session) mergeLock(lane string, update lockRevision) {
	if s.lockUpdates == nil {
		s.lockUpdates = map[string]lockRevision{}
	}
	if previous, exists := s.lockUpdates[lane]; !exists || previous.revision < update.revision {
		s.lockUpdates[lane] = update
		delete(s.restorePins, lane)
		s.coldCache = coldCache{}
	}
}

func (o Operations) lockChanged(w http.ResponseWriter, q *http.Request) {
	var in struct {
		Provider *int64  `json:"provider_id"`
		Lane     *string `json:"lane_id"`
		Revision *int64  `json:"revision"`
		Locked   *bool   `json:"locked"`
	}
	if !o.read(w, q, &in) {
		return
	}
	if in.Provider == nil || in.Lane == nil || in.Revision == nil || in.Locked == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid lane lock change"})
		return
	}
	r := o.Registry
	if r.coldDisabled || r.ColdGuards == nil {
		writeJSON(w, 503, map[string]string{"detail": "Capacity planner not initialized"})
		return
	}
	r.mu.Lock()
	if s := r.sessions[*in.Provider]; s != nil {
		s.mergeLock(*in.Lane, lockRevision{*in.Revision, *in.Locked})
		s.requestRestore()
	}
	r.mu.Unlock()
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (r *Registry) reconcileLockedLanes(s *session) {
	// Deletion rewrites the durable records while captures are held. A capture
	// must not store a snapshot prepared before that rewrite afterwards.
	r.modelUpdates.RLock()
	defer r.modelUpdates.RUnlock()
	store, ok := r.ColdGuards.(restoreStore)
	if !ok {
		return
	}
	r.mu.Lock()
	if !r.canPlan(s) || s.residency.mutating() || s.cold != nil || len(s.Runtime["lanes"]) == 0 {
		r.mu.Unlock()
		return
	}
	lanes := slices.DeleteFunc(slices.Clone(s.residency.rows), s.deletedLane)
	retry := maps.Clone(s.restoreRetry)
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(s.life, 5*time.Second)
	defer cancel()
	job, snapshot, e := store.captureLocked(ctx, s.Provider, lanes, retry)
	if e != nil {
		log.Printf("worker %d reading locked lanes: %v", s.Provider, e)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sessions[s.Provider] != s {
		return
	}
	if s.acceptRestoreSnapshot(snapshot) {
		r.wakeScheduler()
	}
	if !r.canPlan(s) || s.residency.mutating() || s.cold != nil {
		return
	}
	// A locked copy that cannot fit must not suppress another copy.
	for ; job != nil; job = job.next {
		action := &residencyAction{model: job.model, lane: job.id, command: job.command}
		if !r.canRestore(s, job, action) {
			continue
		}
		s.residency.action = action
		s.residency.draining = job.command == "sleep_lane"
		r.wakeScheduler()
		go r.restoreLane(store, s, action, job)
		return
	}
}
func (r *Registry) canRestore(s *session, job *restoreWork, action *residencyAction) bool {
	if update, ok := s.lockUpdates[job.lock]; ok && (update.revision > job.revision || update.revision == job.revision && !update.held) {
		return false
	}
	if s.deletedModels[job.model] || r.benchmarkHeldLocked(s.Provider, job.model, job.id) || !s.actions[job.command] {
		return false
	}
	l, found := s.residency.lane(job.id)
	if job.command == "add_lane" {
		profile := s.residency.profiles[job.model]
		action.hostMB = max(action.hostMB, profile.hostFootprint(job.model, s.residency.rows, job.restoreTP(), false))
		return !found && hostFits(s.Runtime, action.hostMB, 0)
	}
	if !found || l.Model != job.model || l.Transition != "" || busyLane(s, l) {
		return false
	}
	if job.command == "sleep_lane" {
		return canSleep(s, l, 1)
	}
	return job.command != "wake_lane" || s.canWakeLockedLane(l, job.revision)
}

func (s *session) canWakeLockedLane(l coldLane, revision int64) bool {
	if s.lockUpdates["*"].held || s.lockUpdates[l.ID] != (lockRevision{revision, true}) {
		return false
	}
	if !l.idleCandidate() || l.State == "starting" || s.cold != nil || len(s.residency.restarting) > 0 {
		return false
	}
	// Check only the locked lane's physical devices. Another copy can
	// already be serving, and this action is never allowed to evict.
	p := placementFor(s, l.Model)
	if l.State == "sleeping" {
		l.Sleep = "sleeping"
	}
	return p != nil && p.summary.wakePlan(l.Model, []coldLane{l}, p.profile, p.mem) != nil
}

func (job *restoreWork) confirmed(l coldLane) bool {
	switch job.command {
	case "wake_lane":
		return l.serving()
	case "sleep_lane":
		return l.Sleep == "sleeping" || l.State == "sleeping"
	case "add_lane":
		return l.State == "running" || l.State == "loaded"
	}
	return false
}

func (r *Registry) restoreLane(store restoreStore, s *session, a *residencyAction, job *restoreWork) {
	ctx, stop := context.WithTimeout(s.life, 30*time.Minute)
	defer stop()
	success := false
	retry := job.command != "wake_lane"
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		if s.residency.action != a {
			return
		}
		s.residency.action = nil
		s.residency.draining = false
		if !success && retry {
			if s.restoreRetry == nil {
				s.restoreRetry = map[string]time.Time{}
			}
			now := time.Now()
			maps.DeleteFunc(s.restoreRetry, func(_ string, t time.Time) bool { return !now.Before(t) })
			delay := r.coldLoadDelay
			if job.command == "wake_lane" {
				delay = r.coldWakeDelay
			}
			s.restoreRetry[job.id] = now.Add(delay)
		}
		if job.command == "add_lane" && success {
			s.requestRestore()
		}
		r.wakeScheduler()
	}()
	held, e := store.restoreStillHeld(ctx, s.Provider, job)
	if e != nil || !held {
		return
	}
	params := map[string]any{"lane_id": job.id}
	switch job.command {
	case "add_lane":
		params = maps.Clone(job.config)
		params["lane_id"] = job.id
	case "sleep_lane":
		params["level"], params["mode"] = 1, "wait"
	}
	var at int
	reply, e := r.commandObserved(ctx, s.Provider, job.command, params, s, func() bool {
		at = s.statuses
		return r.canPlan(s) && s.residency.action == a && r.canRestore(s, job, a)
	}, func() { retry = true })
	if e != nil {
		return
	}
	if job.command == "sleep_lane" && reply.Reason != hostRAMPressure {
		if e = store.settleRestoreSleep(ctx, s.Provider, job); e != nil {
			log.Printf("worker %d settling locked sleeper: %v", s.Provider, e)
		}
	}
	if !reply.Success {
		return
	}
	for {
		r.mu.Lock()
		l, live := s.residency.lane(job.id)
		deleted := s.deletedModels[job.model]
		settled := s.statuses > at && live && l.Model == job.model && l.Transition == ""
		success = settled && job.confirmed(l)
		failed := settled && l.State == "error"
		if job.command == "wake_lane" && s.statuses > at && (!live || l.Model != job.model) {
			failed = true
			retry = false
		}
		changed := r.changeLocked()
		r.mu.Unlock()
		if success || failed || deleted {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}
