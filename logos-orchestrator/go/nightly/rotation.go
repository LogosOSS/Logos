package nightly

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/worker"
)

const capacityWaiting = "waiting_for_capacity"

type schedule struct {
	pair, model, provider               int64
	enabled                             bool
	day, state, providerName, modelName string
	revision, lastRevision              int64
	updated                             time.Time
	recovery, optimizer                 data
	report                              []data
}

func (a *API) schedules(ctx context.Context, overview bool) ([]schedule, error) {
	rows, e := a.DB.QueryContext(ctx, `SELECT n.model_provider_id,coalesce(mp.model_id,0),coalesce(mp.provider_id,0),coalesce(p.name,''),coalesce(m.name,''),n.enabled,coalesce(n.last_run_date::text,''),n.status,n.window_revision,n.last_run_window_revision,n.updated_at,n.recovery,n.optimizer,n.report
 FROM nightly_benchmarks n LEFT JOIN model_provider mp ON mp.id=n.model_provider_id
 LEFT JOIN models m ON m.id=mp.model_id LEFT JOIN providers p ON p.id=mp.provider_id
 WHERE NOT $1 OR (m.id IS NOT NULL AND p.id IS NOT NULL)
 ORDER BY n.last_run_date NULLS FIRST,
   CASE WHEN NOT $1 AND n.status IN ('continuing','waiting_for_capacity') THEN n.updated_at END NULLS FIRST,
   n.model_provider_id`, overview)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []schedule{}
	for rows.Next() {
		var s schedule
		var rec, opt, report []byte
		if e = rows.Scan(&s.pair, &s.model, &s.provider, &s.providerName, &s.modelName, &s.enabled, &s.day, &s.state, &s.revision, &s.lastRevision, &s.updated, &rec, &opt, &report); e != nil {
			return nil, e
		}
		if rec != nil {
			if e = decode(rec, &s.recovery); e != nil {
				return nil, e
			}
		}
		if e = decode(opt, &s.optimizer); e != nil {
			return nil, e
		}
		if e = decode(report, &s.report); e != nil {
			return nil, e
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
func slots() int {
	n, e := strconv.Atoi(setting("LOGOS_NIGHTLY_MAX_PAIRS", "2"))
	if e != nil {
		return 2
	}
	return max(1, n)
}
func (s schedule) usesSlot(day string) bool {
	return s.day == day && sub(s.optimizer, "nightly_session", "slot_released") != true
}
func (s schedule) claimable(now time.Time, day string) bool {
	if !s.enabled || s.recovery != nil {
		return false
	}
	if s.day != day || s.revision != s.lastRevision {
		return true
	}
	if s.state == capacityWaiting {
		return s.updated.IsZero() || now.Sub(s.updated) >= time.Minute
	}
	return s.state == "continuing" || s.state == "running"
}
func (s schedule) session(day string) data {
	v := obj(s.optimizer["nightly_session"])
	if str(v["date"]) != day || int64(numeric(v["window_revision"])) != s.revision {
		return nil
	}
	return v
}

type block struct {
	provider      int64
	plan, members []int64
}
type placement struct{ pair, provider int64 }

func workerBlocks(rows []schedule, candidates []placement, day string, slots, parallel int) []block {
	plans := map[int64][]int64{}
	byID := map[int64]schedule{}
	for _, s := range rows {
		byID[s.pair] = s
		session := s.session(day)
		raw, ok := session["worker_plan"]
		if !ok {
			continue
		}
		plan := []int64{}
		for _, p := range arr(raw) {
			plan = append(plan, int64(numeric(p)))
		}
		plans[int64(numeric(session["worker_id"]))] = plan
	}
	filtered := []placement{}
	for _, p := range candidates {
		plan, exists := plans[p.provider]
		if !exists || slices.Contains(plan, p.pair) {
			filtered = append(filtered, p)
		}
	}
	score := func(p placement) int {
		s := byID[p.pair]
		waiting := s.day == day && s.state == capacityWaiting && s.revision == s.lastRevision
		n := 0
		if waiting {
			n += 4
		}
		if _, ok := plans[p.provider]; !ok || waiting {
			n += 2
		}
		if !s.usesSlot(day) {
			n++
		}
		return n
	}
	sort.SliceStable(filtered, func(i, j int) bool { return score(filtered[i]) < score(filtered[j]) })
	var result []block
	byProvider := map[int64]int{}
	for len(filtered) > 0 {
		seen := map[int64]bool{}
		var deferred []placement
		for _, p := range filtered {
			if len(seen) >= max(1, parallel) || seen[p.provider] {
				deferred = append(deferred, p)
				continue
			}
			seen[p.provider] = true
			if !byID[p.pair].usesSlot(day) {
				if slots <= 0 {
					continue
				}
				slots--
			}
			i, ok := byProvider[p.provider]
			if !ok {
				i = len(result)
				byProvider[p.provider] = i
				result = append(result, block{provider: p.provider})
			}
			result[i].members = append(result[i].members, p.pair)
		}
		filtered = deferred
	}
	for i, b := range result {
		plan, ok := plans[b.provider]
		if !ok {
			plan = b.members[:min(12, len(b.members))]
		}
		result[i].plan = plan
		var members []int64
		for _, id := range plan {
			if slices.Contains(b.members, id) {
				members = append(members, id)
			}
		}
		result[i].members = members
	}
	return result
}
func (a *API) lockIDs(ctx context.Context, provider int64) (map[string]bool, error) {
	rows, e := a.DB.QueryContext(ctx, "SELECT lane_id FROM lane_locks WHERE provider_id=$1 AND locked", provider)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids[id] = true
	}
	return ids, rows.Err()
}
func serving(lane data) bool {
	return slices.Contains([]string{"loaded", "running"}, str(lane["runtime_state"])) && lane["sleep_state"] != "sleeping"
}
func selectedLane(runtime data, model string, locked map[string]bool) data {
	rows := arr(runtime["lanes"])
	gpuSets := map[string]map[int]bool{}
	for _, v := range rows {
		lane := obj(v)
		if !slices.Contains([]string{"starting", "loaded", "running", "sleeping"}, str(lane["runtime_state"])) {
			continue
		}
		selector := str(lane["occupied_gpu_devices"])
		if selector == "" {
			selector = str(sub(lane, "lane_config", "gpu_devices"))
		}
		set := map[int]bool{}
		for _, t := range strings.Split(selector, ",") {
			if n, e := strconv.Atoi(strings.TrimSpace(t)); e == nil && n >= 0 {
				set[n] = true
			}
		}
		gpuSets[str(lane["lane_id"])] = set
	}
	var matches []data
	for _, v := range rows {
		l := obj(v)
		if str(l["model"]) != model || !serving(l) || sub(l, "lane_config", "vllm") != true {
			continue
		}
		id := str(l["lane_id"])
		shared := false
		for other, gpus := range gpuSets {
			if other != id {
				for n := range gpuSets[id] {
					if gpus[n] {
						shared = true
						break
					}
				}
			}
		}
		if !shared {
			matches = append(matches, l)
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		a, b := matches[i], matches[j]
		x, y := str(a["lane_id"]), str(b["lane_id"])
		if locked[x] != locked[y] {
			return !locked[x]
		}
		if (a["is_static"] == true) != (b["is_static"] == true) {
			return a["is_static"] == true
		}
		return x < y
	})
	if len(matches) == 0 {
		return nil
	}
	return matches[0]
}
func (a *API) eligible(ctx context.Context, id int64) (target, worker.Snapshot, data, error) {
	t, e := a.target(ctx, id)
	var s worker.Snapshot
	if errors.Is(e, sql.ErrNoRows) {
		return t, s, nil, bad("The scheduled model/worker deployment no longer exists")
	}
	if e != nil {
		return t, s, nil, e
	}
	if t.Kind != "logosnode" {
		return t, s, nil, bad("Nightly benchmarks require a Logos worker")
	}
	if a.Registry == nil {
		return t, s, nil, bad("The selected worker must be online and healthy")
	}
	s, e = a.Registry.Snapshot(t.Provider)
	runtime := runtimeData(s)
	if e != nil || !s.HasStatus || sub(runtime, "node_health", "healthy") == false || slices.Contains(a.Registry.CalibratingProviders(), t.Provider) || a.Registry.IsCordoned(t.Provider) {
		return t, s, nil, bad("The selected worker must be online and healthy")
	}
	locks, e := a.lockIDs(ctx, t.Provider)
	if e != nil {
		return t, s, nil, e
	}
	if locks["*"] {
		return t, s, nil, bad("The selected worker is locked")
	}
	if runtime["supports_nightly_gpu_budget"] != true {
		return t, s, nil, bad("Update this worker to support Nightly GPU budgets")
	}
	l := selectedLane(runtime, t.Name, locks)
	if l != nil {
		limits, e := workerLimits(runtime, t.Name, str(l["lane_id"]), nil)
		if e != nil {
			return t, s, nil, bad(e.Error())
		}
		overrides := data{}
		for _, k := range []string{"max_num_seqs", "max_num_batched_tokens"} {
			if n := sub(limits, "current", k); numeric(n) > 0 {
				overrides[k] = n
			}
		}
		if e = validateWorkerOverrides(overrides, limits, true); e != nil {
			return t, s, nil, bad(e.Error())
		}
	}
	return t, s, l, nil
}
func (a *API) overview(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	ctx := r.Context()
	window, e := a.readWindow(ctx)
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	start, end, e := window.bounds(now)
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	rows, e := a.schedules(ctx, true)
	if e != nil {
		fail(w, 503, "Benchmark storage unavailable")
		return
	}
	today := start.Format(time.DateOnly)
	tomorrow := start.AddDate(0, 0, 1).Format(time.DateOnly)
	claimed := 0
	blocked := false
	if e = a.DB.QueryRowContext(ctx, `SELECT count(*) FILTER(WHERE last_run_date=$1::date AND COALESCE(optimizer->'nightly_session'->>'slot_released','false')!='true'),coalesce(bool_or(recovery IS NOT NULL),false) FROM nightly_benchmarks`, today).Scan(&claimed, &blocked); e != nil {
		fail(w, 503, "Benchmark storage unavailable")
		return
	}
	maxPairs := slots()
	parallel, e := nodeLimit()
	if e != nil {
		fail(w, 503, e.Error())
		return
	}
	continued := false
	out := make([]data, 0, len(rows))
	var pairs = map[string][]placement{}
	lookup := map[int64]data{}
	for _, s := range rows {
		rescheduled := s.day == today && s.revision != s.lastRevision
		continuing := s.day == today && (rescheduled || slices.Contains([]string{"running", "continuing", capacityWaiting}, s.state))
		space := claimed < maxPairs || continuing && s.usesSlot(today)
		if s.enabled && continuing && space && now.Before(end) {
			continued = true
		}
		next := today
		if !now.Before(end) || !space {
			next = tomorrow
		}
		recent := s.day != "" && s.day <= today && s.day >= start.AddDate(0, 0, -7).Format(time.DateOnly) && slices.ContainsFunc(s.report, func(v data) bool { return v["status"] == "success" })
		state, reason := "disabled", "Nightly runs are disabled"
		switch {
		case s.recovery != nil:
			state, reason = "blocked", "Worker recovery is pending"
			if s.state == "running" || s.state == "preparing" {
				state, reason = "busy", "Benchmark model is reserved for testing or restoration"
			}
		case !s.enabled:
		case blocked:
			state, reason = "blocked", "Automatic benchmarks wait for the reserved worker"
		case s.day == next && !rescheduled && s.state != capacityWaiting:
			switch {
			case s.state == "continuing" || s.state == "running":
				state, reason = "next", "Another optimization round in this window; production configuration confirmed"
			case recent:
				state, reason = "recent", "Already tested in this window"
			default:
				state, reason = "waiting", "Already attempted in this window"
			}
		default:
			_, _, _, e := a.eligible(ctx, s.pair)
			if e != nil {
				var b invalidInput
				if !errors.As(e, &b) {
					fail(w, 503, "Benchmark storage unavailable")
					return
				}
				state, reason = "blocked", e.Error()
			} else if s.day == next && !rescheduled && s.state == capacityWaiting {
				state, reason = "waiting", "Waiting for enough free memory for the benchmark"
			} else if rescheduled && next == today {
				state, reason = "next", "The updated benchmark window can run today"
			} else {
				state, reason = "queued", "Later in the automatic benchmarks rotation"
			}
		}
		item := data{"model_id": s.model, "model_provider_id": s.pair, "provider_name": s.providerName, "state": state, "reason": reason, "recent_success": recent, "last_run_date": nil, "next_date": nil}
		if s.day != "" {
			item["last_run_date"] = s.day
		}
		if s.enabled {
			item["next_date"] = next
		}
		if state == "queued" || state == "next" {
			pairs[next] = append(pairs[next], placement{s.pair, s.provider})
		}
		out = append(out, item)
		lookup[s.pair] = item
	}
	for _, day := range []string{today, tomorrow} {
		remaining := maxPairs
		if day == today {
			remaining -= claimed
		} else if claimed >= maxPairs && continued {
			continue
		}
		for _, b := range workerBlocks(rows, pairs[day], day, remaining, parallel) {
			for _, id := range b.members {
				item := lookup[id]
				if item["state"] == "queued" {
					item["state"] = "next"
					item["reason"] = "Candidate for the next window; subject to worker availability and calibration"
				}
			}
		}
	}
	next := ""
	for _, v := range out {
		d := str(v["next_date"])
		if d != "" && (next == "" || d < next) {
			next = d
		}
	}
	if next == "" {
		next = today
		if !now.Before(end) || claimed >= maxPairs {
			next = tomorrow
		}
	}
	reply(w, 200, data{"schedules": out, "next_date": next, "window": window})
}
