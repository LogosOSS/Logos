package worker

import (
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A booking carries only the destinations already allowed for this request.
type replicaWork struct {
	providers []int64
	tokens    int
}
type engineKey struct {
	provider      int64
	session, lane string
}
type engineLoad struct {
	key                              engineKey
	stamp                            time.Time
	running, waiting, busy, headroom float64
	window                           int
	bookings                         []replicaWork
	histogram                        telemetry
}

type contention struct {
	rate, seconds float64
	tokens        int
}

type pressureWindow struct {
	stamps   map[engineKey]time.Time
	history  map[engineKey]telemetry
	baseline map[engineKey]telemetry
	previous map[int64]contention
}

func engineGauge(raw json.RawMessage) (float64, bool) {
	n, err := strconv.ParseFloat(strings.Trim(string(raw), "\""), 64)
	return n, err == nil && n >= 0 && !math.IsInf(n, 0)
}

func engineTime(s *session, now time.Time) time.Time {
	var stamp time.Time
	if json.Unmarshal(s.Runtime["timestamp"], &stamp) != nil || stamp.Sub(now).Abs() > coldSeconds("LOGOSNODE_STATS_STALE_AFTER_SECONDS", 30*time.Second) {
		return time.Time{}
	}
	return stamp
}

func (s *session) engineLoad(l coldLane, stamp time.Time) (engineLoad, bool) {
	running, ok := engineGauge(l.Backend.Running)
	waiting, valid := engineGauge(l.Backend.Waiting)
	if !ok || !valid || l.Transition != "" || s.residency.blocked(l.ID) {
		return engineLoad{}, false
	}
	for _, ready := range s.warm.lanes {
		if ready.id != l.ID || ready.model != l.Model {
			continue
		}
		load := engineLoad{key: engineKey{s.Provider, s.ID, l.ID}, stamp: stamp, window: ready.window, running: running, waiting: waiting,
			busy: max(ready.running, float64(s.warm.active[l.ID])), headroom: float64(max(0, ready.step-s.warm.fresh[l.ID]))}
		for lease, work := range s.warm.bookings {
			if lease.Lane == l.ID && lease.model == l.Model {
				load.bookings = append(load.bookings, work)
			}
		}
		_ = json.Unmarshal(l.Backend.TPOT, &load.histogram)
		return load, true
	}
	return engineLoad{}, false
}

// A loading or waking copy must finish before another measurement starts.
func (r *Registry) measuredLoads(now time.Time, pending *coldProposal) map[string][]engineLoad {
	loads := map[string][]engineLoad{}
	blocked := map[string]bool{}
	for _, s := range r.sessions {
		for p := range s.pendingLoads {
			if p != pending {
				blocked[p.model] = true
			}
		}
		if a := s.residency.action; a != nil {
			blocked[a.target] = true
			blocked[a.model] = true
		}
		stamp := engineTime(s, now)
		if !r.canPlan(s) || stamp.IsZero() {
			continue
		}
		for _, l := range s.residency.rows {
			if l.State == "starting" || l.Transition == "waking" {
				blocked[l.Model] = true
			}
			if r.benchmarkHeldLocked(s.Provider, l.Model, l.ID) {
				continue
			}
			if load, ok := s.engineLoad(l, stamp); ok {
				loads[l.Model] = append(loads[l.Model], load)
			}
		}
	}
	for model := range blocked {
		delete(loads, model)
	}
	return loads
}

// A cumulative counter reset or a changed set of buckets starts a new baseline.
func slowdown(previous, current telemetry) float64 {
	if !validHistogram(previous) || !validHistogram(current) || len(previous) != len(current) {
		return 0
	}
	typical := num(bucketQuantile(previous, .5))
	delta := make(telemetry, len(current))
	for k, v := range current {
		if previous[k] == nil {
			return 0
		}
		delta[k] = num(v) - num(previous[k])
	}
	if !validHistogram(delta) || typical <= 0 {
		return 0
	}
	recent := num(bucketQuantile(delta, .5))
	if recent <= typical || math.IsInf(recent, 0) || math.IsNaN(recent) {
		return 0
	}
	return 1 - typical/recent
}

func addPressure(rates map[int64]contention, work replicaWork, weight float64, spare []engineLoad) {
	for _, l := range spare {
		if (l.window == 0 || l.window >= work.tokens) && slices.Contains(work.providers, l.key.provider) {
			return
		}
	}
	for i, id := range work.providers {
		if slices.Contains(work.providers[:i], id) {
			continue
		}
		c := rates[id]
		c.tokens = max(c.tokens, work.tokens)
		c.rate += weight
		rates[id] = c
	}
}
func (l *engineLoad) share(rates map[int64]contention, weight float64, spare []engineLoad) {
	if len(l.bookings) == 0 {
		addPressure(rates, replicaWork{providers: []int64{l.key.provider}}, weight, spare)
		return
	}
	for _, w := range l.bookings {
		addPressure(rates, w, weight/float64(len(l.bookings)), spare)
	}
}

func (w *pressureWindow) rates(lanes []engineLoad, queue []*warmWaiter) map[int64]contention {
	rates := map[int64]contention{}
	for _, q := range queue {
		if q.ctx.Err() == nil && benchmarkPermit(q.ctx) == nil {
			addPressure(rates, replicaWork{q.providers, q.tokens}, 1, nil)
		}
	}
	var clear, spare []engineLoad
	busy, available := map[int64]float64{}, map[int64]float64{}
	slower := map[engineKey]float64{}
	for _, l := range lanes {
		busy[l.key.provider] += l.busy
		if l.waiting > 0 {
			continue
		}
		clear = append(clear, l)
		available[l.key.provider] += l.headroom
		if f := slowdown(w.history[l.key], l.histogram); f > 0 && l.running > 1 {
			slower[l.key] = f
		} else if l.headroom > 0 || l.busy == 0 {
			spare = append(spare, l)
		}
	}
	for _, l := range lanes {
		if l.waiting > 0 {
			l.share(rates, l.waiting, clear)
		} else if factor := slower[l.key]; factor > 0 && busy[l.key.provider] > 0 {
			n := busy[l.key.provider]
			l.share(rates, (l.running-1)*factor*n/(n+available[l.key.provider]), spare)
		}
	}
	return rates
}

func (w *pressureWindow) interval(lanes []engineLoad) (time.Duration, bool) {
	if len(lanes) != len(w.stamps) {
		return 0, true
	}
	elapsed := time.Duration(math.MaxInt64)
	stale := coldSeconds("LOGOSNODE_STATS_STALE_AFTER_SECONDS", 30*time.Second)
	for _, l := range lanes {
		stamp, ok := w.stamps[l.key]
		if !ok || l.stamp.Sub(stamp) > stale {
			return 0, true
		}
		elapsed = min(elapsed, l.stamp.Sub(stamp))
	}
	return elapsed, elapsed > 0
}

// Count only contention present at both ends of a fresh reporting interval.
// Several worker timers can inspect the same engine report under Registry.mu.
func (w *pressureWindow) observe(lanes []engineLoad, queue []*warmWaiter) map[int64]contention {
	elapsed, fresh := w.interval(lanes)
	if !fresh {
		return nil
	}
	if elapsed <= 0 {
		w.history = nil
		w.previous = nil
	}
	rates := w.rates(lanes, queue)
	for id, c := range rates {
		if prev, ok := w.previous[id]; ok {
			c.seconds = prev.seconds + elapsed.Seconds()*min(prev.rate, c.rate)
			rates[id] = c
		}
	}
	w.stamps = map[engineKey]time.Time{}
	w.baseline = w.history
	w.history = map[engineKey]telemetry{}
	for _, l := range lanes {
		w.stamps[l.key] = l.stamp
		w.history[l.key] = l.histogram
	}
	w.previous = rates
	return rates
}
