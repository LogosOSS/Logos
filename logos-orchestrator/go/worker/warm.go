package worker

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// warmState belongs to a single socket session. A reconnect drops its bookings,
// and a late release from the old session cannot affect the new worker.
type warmState struct {
	started              map[string]map[*WarmLease]time.Time
	bookings             map[*WarmLease]replicaWork
	lanes                []warmLane
	vram                 *vramSnapshot
	active, fresh, turns map[string]int
	liveLanes            map[string]int
	healthy              bool
}

// Each runtime lane contributes a fixed share to the model's in-flight limit.
// num_parallel and free KV space pace new work between reports independently.
func bookingLimit(liveLanes int) int {
	return 200 * max(1, liveLanes)
}

type warmLane struct {
	id, model                           string
	window, step                        int
	running, parallel, waiting, service float64
	// running tracks occupied slots for admission. The engine's own gauge
	// excludes accepted requests still waiting for a slot.
	engineRunning float64
	medianTTFT    float64
}
type laneTelemetry struct {
	ID         string          `json:"lane_id"`
	Model      string          `json:"model"`
	State      string          `json:"runtime_state"`
	Sleep      string          `json:"sleep_state"`
	Transition string          `json:"transition"`
	Cold       bool            `json:"cold_marked"`
	Length     json.RawMessage `json:"context_length"`
	Active     json.RawMessage `json:"active_requests"`
	Parallel   json.RawMessage `json:"num_parallel"`
	Backend    struct {
		Length      json.RawMessage `json:"max_model_len"`
		TPOT        json.RawMessage `json:"tpot_histogram"`
		TTFT        json.RawMessage `json:"ttft_histogram"`
		Service     json.RawMessage `json:"e2e_latency_p50_seconds"`
		Running     json.RawMessage `json:"requests_running"`
		Waiting     json.RawMessage `json:"queue_waiting"`
		Usage       json.RawMessage `json:"gpu_cache_usage_percent"`
		LegacyUsage json.RawMessage `json:"gpu_cache_usage_perc"`
	} `json:"backend_metrics"`
}

func (l *laneTelemetry) serving() bool {
	if l.ID == "" || l.Model == "" || l.Cold || l.Sleep == "sleeping" || (l.State != "loaded" && l.State != "running") {
		return false
	}
	switch l.Transition {
	case "draining", "falling_asleep", "stopping":
		return false
	}
	return true
}

func signalNumber(raw json.RawMessage) float64 {
	n, _ := strconv.ParseFloat(strings.Trim(string(raw), "\""), 64)
	if !(n >= 0) || math.IsInf(n, 0) {
		return 0
	}
	return n
}

// Read the cumulative histogram once per status. A median in the open
// upper bucket has no finite estimate, even when lower bounds exist.
func warmTokenMedian(raw json.RawMessage) float64 {
	var h telemetry
	if len(raw) == 0 || json.Unmarshal(raw, &h) != nil || !validHistogram(h) || num(h["+Inf"]) == 0 {
		return 0
	}
	for bound, count := range h {
		if bound != "+Inf" && num(count) >= num(h["+Inf"])/2 {
			median := num(bucketQuantile(h, .5))
			if median > 0 && !math.IsInf(median, 0) {
				return median
			}
			return 0
		}
	}
	return 0
}

func (s *warmState) observe(snapshot map[string]json.RawMessage) {
	var rows []warmLaneReport
	var prof map[string]contextProfile
	var status struct {
		Healthy *bool `json:"healthy"`
	}
	_ = json.Unmarshal(snapshot["node_health"], &status)
	s.healthy = status.Healthy == nil || *status.Healthy
	_ = json.Unmarshal(snapshot["model_profiles"], &prof)
	lanesOK := json.Unmarshal(snapshot["lanes"], &rows) == nil
	s.vram = observeVRAM(snapshot["devices"], rows, lanesOK)
	s.lanes = s.lanes[:0]
	if s.turns == nil {
		s.turns = map[string]int{}
		s.active = map[string]int{}
		s.fresh = map[string]int{}
		s.liveLanes = map[string]int{}
	}
	clear(s.fresh)
	clear(s.liveLanes)
	live := make(map[string]bool, len(rows))
	for _, row := range rows {
		live[row.ID] = true
		if row.Model != "" && row.ID != "" && row.State != "stopped" && row.State != "error" {
			s.liveLanes[row.Model]++
		}
		if !row.serving() {
			continue
		}
		window := reportedTokens(row.Backend.Length)
		if window == 0 {
			window = reportedTokens(row.Length)
			if window == 4096 {
				window = 0
			}
		}
		if window == 0 {
			window = reportedTokens(prof[row.Model].Calibrated)
		}
		if window == 0 {
			window = reportedTokens(prof[row.Model].Native)
		}
		parallel := max(1.0, signalNumber(row.Parallel))
		usage := row.Backend.Usage
		if len(usage) == 0 || string(usage) == "null" {
			usage = row.Backend.LegacyUsage
		}
		engineRunning := signalNumber(row.Backend.Running)
		s.lanes = append(s.lanes, warmLane{
			id: row.ID, model: row.Model, window: window, step: max(1, int(parallel*max(0.0, 1-signalNumber(usage)/100))),
			running: max(signalNumber(row.Active), engineRunning), engineRunning: engineRunning, parallel: parallel,
			medianTTFT: warmTokenMedian(row.Backend.TTFT),
			waiting:    signalNumber(row.Backend.Waiting), service: signalNumber(row.Backend.Service),
		})
	}
	for id := range s.turns {
		if !live[id] {
			delete(s.turns, id)
		}
	}
}

type laneRank struct {
	otherPrefix        int
	shortfall          int
	waiting, occupancy float64
	turn               int
	provider           int64
	lane               string
}

func (a laneRank) compare(b laneRank) int {
	return cmp.Or(cmp.Compare(a.shortfall, b.shortfall), cmp.Compare(a.waiting, b.waiting), cmp.Compare(a.occupancy, b.occupancy), cmp.Compare(a.turn, b.turn), cmp.Compare(a.otherPrefix, b.otherPrefix), cmp.Compare(a.provider, b.provider), cmp.Compare(a.lane, b.lane))
}

type WarmLease struct {
	// Booked requests for this provider and model, including this request.
	// Queued requests did not have a bound provider at arrival.
	UtilizationAtArrival *float64
	// A queued request may be dispatched on a different worker. Zero means
	// that no separate queue prediction was made.
	PredictedProvider int64
	Provider          int64
	Lane              string
	model             string
	vram              *vramSnapshot
	session           *session
	registry          *Registry
	epoch             int
	once              sync.Once
}

func (r *Registry) wakeScheduler() {
	if r.warmChanged != nil {
		close(r.warmChanged)
		r.warmChanged = nil
	}
}
func (r *Registry) canUseWarmLane(s *session, l warmLane, model string, permit *BenchmarkReservation) bool {
	return l.model == model && !s.loadingLane(l.id) && !s.residency.blocked(l.id) && r.benchmarkAllows(s, model, l.id, permit)
}

func (r *Registry) bestWarmLocked(providers []int64, model string, tokens int, preferred int64, permit *BenchmarkReservation) (*session, laneRank) {
	var chosen *session
	var best laneRank
	for _, id := range providers {
		s, err := r.active(id)
		if err != nil || !s.HasStatus || s.calibrating || !s.warm.healthy || r.cordonedLocked(id) || !r.benchmarkAllows(s, model, "", permit) {
			continue
		}
		if len(s.Capabilities) > 0 && !slices.Contains(s.Capabilities, model) {
			continue
		}
		full := s.bookedModels[model] >= bookingLimit(s.warm.liveLanes[model])
		for _, l := range s.warm.lanes {
			if !r.canUseWarmLane(s, l, model, permit) {
				continue
			}
			fresh := s.warm.fresh[l.id]
			rank := laneRank{waiting: l.waiting, occupancy: (max(l.running, float64(s.warm.active[l.id]-fresh)) + float64(fresh)) / l.parallel,
				turn: max(r.warmRound[model]-1, s.warm.turns[l.id]), provider: id, lane: l.id}
			if preferred != 0 && id != preferred {
				rank.otherPrefix = 1
			}
			if l.window > 0 {
				rank.shortfall = max(0, tokens-l.window)
			}
			// A shorter idle lane must not displace a fitting lane whose queue can drain.
			// Wait for the worker's next status if the best fit has engine pressure.
			if full || fresh >= l.step {
				rank.waiting = max(1.0, rank.waiting)
			}
			if chosen == nil || rank.compare(best) < 0 {
				chosen, best = s, rank
			}
		}
	}
	return chosen, best
}

func (r *Registry) acquireWarmLocked(providers []int64, model string, tokens int, preferred int64, permit *BenchmarkReservation) *WarmLease {
	chosen, best := r.bestWarmLocked(providers, model, tokens, preferred, permit)
	if chosen == nil || best.waiting > 0 {
		return nil
	}
	if r.warmRound == nil {
		r.warmRound = map[string]int{}
	}
	turn := best.turn + 1
	r.warmRound[model] = max(r.warmRound[model], turn)
	chosen.warm.turns[best.lane] = turn
	if chosen.bookedModels == nil {
		chosen.bookedModels = map[string]int{}
	}
	chosen.bookedModels[model]++
	chosen.warm.active[best.lane]++
	chosen.warm.fresh[best.lane]++
	now := time.Now()
	chosen.residency.recordUse(best.lane, now)
	lease := &WarmLease{
		model: model, Provider: chosen.Provider, Lane: best.lane,
		session: chosen, registry: r, epoch: chosen.statuses, vram: chosen.warm.vram,
	}
	if chosen.warm.started == nil {
		chosen.warm.started = make(map[string]map[*WarmLease]time.Time)
	}
	if chosen.warm.started[best.lane] == nil {
		chosen.warm.started[best.lane] = make(map[*WarmLease]time.Time)
	}
	chosen.warm.started[best.lane][lease] = now
	if r.planner.mode == "simple" && r.planner.replicate && permit == nil {
		if chosen.warm.bookings == nil {
			chosen.warm.bookings = map[*WarmLease]replicaWork{}
		}
		chosen.warm.bookings[lease] = replicaWork{slices.Clone(providers), tokens}
	}
	return lease
}

func (l *WarmLease) Release() {
	l.once.Do(func() {
		r := l.registry
		r.mu.Lock()
		defer r.mu.Unlock()
		s := l.session
		s.residency.recordModelActivity(l.model, time.Now())
		delete(s.warm.bookings, l)
		delete(s.warm.started[l.Lane], l)
		if len(s.warm.started[l.Lane]) == 0 {
			delete(s.warm.started, l.Lane)
		}
		if s.bookedModels[l.model] <= 1 {
			delete(s.bookedModels, l.model)
		} else {
			s.bookedModels[l.model]--
		}
		if s.warm.active[l.Lane] <= 1 {
			delete(s.warm.active, l.Lane)
		} else {
			s.warm.active[l.Lane]--
		}
		if s.statuses == l.epoch {
			if s.warm.fresh[l.Lane] <= 1 {
				delete(s.warm.fresh, l.Lane)
			} else {
				s.warm.fresh[l.Lane]--
			}
		}
		r.wakeScheduler()
	})
}
func (l *WarmLease) Stream(ctx context.Context, params map[string]any, idle time.Duration, consume func([]byte) error) error {
	_, err := l.StreamHTTP(ctx, params, idle, func(chunk StreamChunk) error { return consume(chunk.Data) })
	return err
}

// StreamHTTP reports the dispatch and completion times of this command.
// Cancellation before that point must not count as generated work.
func (l *WarmLease) StreamHTTP(ctx context.Context, params map[string]any, idle time.Duration, consume func(StreamChunk) error) (StreamTiming, error) {
	return l.registry.stream(ctx, l.Provider, "infer_stream", params, idle, consume, l.session)
}
func (l *WarmLease) Infer(ctx context.Context, params map[string]any) (Frame, error) {
	return l.registry.command(ctx, l.Provider, "infer", params, l.session)
}
