// Package capacity interprets the orchestrator's serving observations for agent admission.
package capacity

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A nil Lane measures the fleet. An explicitly empty Lane can serve no model.
type Deployment struct{ Provider, Model string }
type Options struct {
	Lane        map[Deployment]bool
	OwnKey      string
	OwnSessions map[string]int
	DiscountOwn bool
	MaxAge      time.Duration
	Now         time.Time
}
type Marker [3]string
type Reading struct {
	Load           float64  `json:"load"`
	BusySlots      int      `json:"busy_slots"`
	TotalSlots     int      `json:"total_slots"`
	QueueTotal     int      `json:"queue_total"`
	OK             bool     `json:"ok"`
	Detail         string   `json:"detail"`
	CachePressure  float64  `json:"cache_pressure"`
	Reclaimable    bool     `json:"reclaimable"`
	OwnSlots       int      `json:"own_slots"`
	Dynamic        bool     `json:"dynamic"`
	AvailableSlots int      `json:"available_slots"`
	Samples        []Marker `json:"sample_id"`
	Observations   []Marker `json:"observation_id"`
}

func Unknown(detail string) Reading { return Reading{Load: 1, Reclaimable: true, Detail: detail} }

// Object members retain their wire order so equally loaded models are selected consistently.
type member[T any] struct {
	id    string
	value T
}
type ordered[T any] []member[T]

func (o *ordered[T]) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(data))
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return fmt.Errorf("expected an object")
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		var v T
		if err := d.Decode(&v); err != nil {
			return err
		}
		*o = append(*o, member[T]{key.(string), v})
	}
	_, err = d.Token()
	return err
}

type runtimeState struct {
	Online   bool            `json:"online"`
	Cordoned bool            `json:"cordoned"`
	Session  string          `json:"session_id"`
	Observed json.RawMessage `json:"observed_at"`
}
type provider struct {
	Runtime runtimeState    `json:"runtime"`
	Models  ordered[*model] `json:"models"`
}
type signals struct {
	Running *float64 `json:"requests_running_current"`
	Waiting *float64 `json:"queue_waiting_current"`
	Max     *float64 `json:"gpu_cache_usage_percent_max"`
	Avg     *float64 `json:"gpu_cache_usage_percent_avg"`
}
type model struct {
	Name            string                     `json:"model_name"`
	Loaded          bool                       `json:"loaded"`
	Parallel        float64                    `json:"lane_parallel"`
	Capacity        float64                    `json:"max_capacity"`
	Active          float64                    `json:"active"`
	Depth           int                        `json:"queue_depth"`
	BenchmarkDepth  json.RawMessage            `json:"benchmark_queue_depth"`
	BenchmarkActive json.RawMessage            `json:"benchmark_active"`
	Reserved        bool                       `json:"benchmark_reserved"`
	Signals         signals                    `json:"scheduler_signals"`
	ActiveBy        map[string]json.RawMessage `json:"active_by_api_key"`
	QueuedBy        map[string]json.RawMessage `json:"queued_by_api_key"`
	Engines         json.RawMessage            `json:"engine_lanes"`
	Admission       struct {
		Can   bool            `json:"can_admit"`
		Limit json.RawMessage `json:"batch_limit"`
	} `json:"admission"`
}
type entry struct {
	pair                    Deployment
	name                    string
	runtime                 runtimeState
	model                   *model
	slots, running, waiting int
	cache                   float64
	resident                bool
}

func number(data json.RawMessage) (float64, bool) {
	if len(data) == 0 || data[0] < '0' && data[0] != '-' || data[0] > '9' {
		return 0, false
	}
	n, err := strconv.ParseFloat(string(data), 64)
	return n, err == nil && !math.IsInf(n, 0) && !math.IsNaN(n)
}
func count(data json.RawMessage) (int, bool) {
	n, ok := number(data)
	return int(n), ok && n >= 0 && n < math.MaxInt
}
func legacyEntry(pid, mid string, p *provider, m *model) entry {
	name := strings.ToLower(strings.TrimSpace(m.Name))
	if name == "" {
		name = strings.ToLower(strings.TrimSpace(mid))
	}
	slots := int(m.Capacity)
	if m.Parallel > 0 {
		slots = int(m.Parallel)
	}
	e := entry{pair: Deployment{pid, mid}, name: name, runtime: p.Runtime, model: m, slots: slots, running: int(m.Active), resident: m.Loaded && slots > 0}
	if m.Signals.Running != nil {
		e.running = int(*m.Signals.Running)
	}
	if m.Signals.Waiting != nil {
		e.waiting = int(*m.Signals.Waiting)
	}
	if m.Signals.Max != nil {
		e.cache = *m.Signals.Max / 100
	} else if m.Signals.Avg != nil {
		e.cache = *m.Signals.Avg / 100
	}
	return e
}
func Parse(payload json.RawMessage, opts Options) (Reading, error) {
	var cluster struct {
		Nodes struct {
			Providers ordered[*provider] `json:"providers"`
		} `json:"logosnode"`
	}
	if err := json.Unmarshal(payload, &cluster); err != nil {
		return Unknown("invalid scheduler data"), err
	}
	var entries []entry
	modern := false
	for _, p := range cluster.Nodes.Providers {
		if p.value == nil {
			continue
		}
		modern = modern || p.value.Runtime.Observed != nil
		for _, m := range p.value.Models {
			if m.value == nil {
				continue
			}
			modern = modern || m.value.Engines != nil
			entries = append(entries, legacyEntry(p.id, m.id, p.value, m.value))
		}
	}
	var live liveSet
	if modern {
		entries, live = normalize(entries, opts)
	}
	r := measure(entries, opts, modern)
	if modern {
		r.Dynamic = true
		if !live.known {
			r.OK = false
			r.Load = 1
			r.Detail = "no fresh engine-capacity observation for the runner's models"
		} else {
			r.AvailableSlots = live.headroom
			r.Samples = sortedMarkers(live.samples)
			r.Observations = sortedMarkers(live.observations)
			r.Detail += fmt.Sprintf("; %d dispatch steps available in the current engine observation", r.AvailableSlots)
		}
	}
	return r, nil
}

type population struct {
	name                                                                   string
	resident                                                               bool
	running, waiting, slots, depth, ledger, ownActive, ownQueued, ownSlots int
	keyed, queueKeyed                                                      bool
	cache                                                                  float64
}

func (p *population) attribute(own int, discount, dynamic bool) (busy, waiting int) {
	if !p.resident {
		depth := p.depth
		if dynamic && discount {
			share := own
			if p.queueKeyed {
				share = p.ownQueued
			}
			depth = max(0, depth-share)
		}
		return 0, p.waiting + depth
	}
	if p.keyed {
		p.ownSlots = p.ownActive
	} else {
		p.ownSlots = min(own, p.running+p.waiting)
	}
	if !discount {
		busy = p.running
		if p.keyed {
			busy = max(busy, p.ledger)
		}
		return busy, p.waiting + p.depth
	}
	if p.keyed {
		busy = max(0, p.running-p.ownActive, p.ledger-p.ownActive)
		wait := p.waiting
		if p.ledger <= p.running+wait {
			wait = max(0, wait-max(0, p.ownActive-p.running))
		}
		queued := own
		if p.queueKeyed {
			queued = p.ownQueued
		}
		return busy, wait + max(0, p.depth-queued)
	}
	mineRunning := min(own, p.running)
	mineWaiting := min(own-mineRunning, p.waiting)
	return p.running - mineRunning, p.waiting - mineWaiting + max(0, p.depth-(own-mineRunning-mineWaiting))
}
func ratio(busy, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(busy) / float64(total)
}
func measure(entries []entry, opts Options, dynamic bool) Reading {
	r := Reading{OK: true, Reclaimable: true}
	if opts.Lane != nil && len(opts.Lane) == 0 {
		r.Load = 1
		r.Reclaimable = false
		r.Detail = "the runner's key reaches no local deployment"
		return r
	}
	mine := map[string]int{}
	for k, n := range opts.OwnSessions {
		mine[strings.ToLower(strings.TrimSpace(k))] = n
	}
	pools := map[string]*population{}
	var active []*population
	var fleetBusy, fleetTotal, unloadedWait int
	for _, e := range entries {
		if e.resident {
			fleetBusy += e.running
			fleetTotal += e.slots
		}
		if opts.Lane != nil && !opts.Lane[e.pair] {
			continue
		}
		p := pools[e.name]
		if p == nil {
			p = &population{name: e.name}
			pools[e.name] = p
		}
		m := e.model
		depth := max(0, m.Depth)
		if b, err := strconv.Atoi(string(m.BenchmarkDepth)); err == nil && b >= 0 && b <= depth {
			depth -= b
		}
		p.depth = max(p.depth, depth)
		if opts.OwnKey != "" && m.QueuedBy != nil {
			p.queueKeyed = true
			n, _ := number(m.QueuedBy[opts.OwnKey])
			p.ownQueued = max(p.ownQueued, int(n))
		}
		if !e.resident {
			unloadedWait += max(0, e.waiting)
			continue
		}
		if !p.resident {
			p.resident = true
			active = append(active, p)
		}
		p.slots += e.slots
		p.running += e.running
		p.waiting += e.waiting
		p.cache = max(p.cache, e.cache)
		p.ledger += max(0, int(m.Active))
		if opts.OwnKey != "" && m.ActiveBy != nil {
			p.keyed = true
			n, _ := number(m.ActiveBy[opts.OwnKey])
			p.ownActive += int(n)
		}
	}
	var totalBusy, totalSlots, ownTotal int
	var worst *population
	var worstRatio, cache float64
	r.QueueTotal = unloadedWait
	for _, p := range pools {
		busy, waiting := p.attribute(mine[p.name], opts.DiscountOwn, dynamic)
		p.running = busy
		r.QueueTotal += waiting
		totalBusy += busy
		totalSlots += p.slots
		ownTotal += p.ownSlots
	}
	fallback := len(opts.Lane) > 0 && totalSlots == 0 && fleetTotal > 0
	if fallback {
		totalBusy, totalSlots, ownTotal = fleetBusy, fleetTotal, 0
	}
	if totalSlots == 0 {
		r.Detail = "no loaded models"
		r.Reclaimable = len(active) > 0
		if r.Reclaimable {
			r.Detail = "no dispatch step currently available"
		}
		return r
	}
	for _, p := range active {
		load := ratio(p.running, p.slots)
		if worst == nil || load > worstRatio {
			worst, worstRatio = p, load
		}
		cache = max(cache, p.cache)
	}
	if len(opts.Lane) > 0 && !fallback && worst != nil {
		totalBusy, totalSlots, ownTotal = worst.running, worst.slots, max(0, worst.ownSlots)
		r.CachePressure = cache
		r.Detail = fmt.Sprintf("%d/%d requests in flight", totalBusy, totalSlots)
		if len(active) > 1 {
			r.Detail += " on " + worst.name
		}
		if cache != 0 {
			r.Detail += fmt.Sprintf(", %.0f%% of a KV cache in use", 100*cache)
		}
	} else {
		r.Detail = fmt.Sprintf("%d/%d slots busy", totalBusy, totalSlots)
		if fallback {
			r.Detail += " across the fleet (none of the runner's own models is resident)"
		}
	}
	r.TotalSlots = totalSlots
	r.BusySlots = min(totalBusy, totalSlots)
	r.OwnSlots = ownTotal
	r.Load = min(1, max(0, ratio(totalBusy, totalSlots)))
	return r
}
func sortedMarkers(set map[Marker]bool) []Marker {
	result := make([]Marker, 0, len(set))
	for key := range set {
		result = append(result, key)
	}
	slices.SortFunc(result, func(a, b Marker) int { return slices.Compare(a[:], b[:]) })
	return result
}
