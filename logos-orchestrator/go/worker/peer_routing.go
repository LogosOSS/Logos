package worker

import (
	"math"
	"math/rand/v2"
	"slices"
)

// PeerRouting distinguishes a single requested or classified model from a
// classifier ranking. Streaming and multipart requests rank by first token.
type PeerRouting struct {
	// QueueEstimates is the immutable snapshot captured before admission.
	// Queued requests use it for the original tier and cold-start protection.
	QueueEstimates             map[int64]Readiness
	ahead                      map[int64]int
	PromptTokens               int
	Completion, MultipleModels bool
}

type readyPeer struct {
	id                          int64
	wait, service, work, weight float64
	idle                        bool
}

func (s *session) routingWeight() float64 {
	if weight := reportedTokens(s.Runtime["gpu_performance_score"]); weight > 0 {
		return float64(weight)
	}
	return 100
}

func (r *Registry) forecast(s *session, model string, preferred int64, request PeerRouting) readyPeer {
	p := readyPeer{id: s.Provider, weight: s.routingWeight()}
	if !r.planner.ettft {
		return p
	}
	depth := request.ahead[s.Provider]
	estimate, _ := r.estimateWithDepth(s.Provider, model, request.PromptTokens, depth)
	p.wait = estimate.Seconds
	if request.MultipleModels {
		// For the same classified model the common weight and scale cancel.
		// A cached prefix saves a quarter of the 60s horizon.
		p.wait = min(p.wait, 60)
		if s.Provider == preferred {
			p.wait -= 15
		}
		return p
	}
	if !request.Completion {
		return p
	}
	var ready, running, added, concurrency float64
	for _, l := range s.warm.lanes {
		if !r.canUseWarmLane(s, l, model, nil) {
			continue
		}
		ready++
		concurrency += max(1, l.parallel, l.running)
		running += l.running
		active := s.warm.active[l.id]
		fresh := s.warm.fresh[l.id]
		added += max(float64(fresh), float64(active)-l.running)
		p.idle = p.idle || l.running == 0
		if l.service > 0 && (p.service == 0 || l.service < p.service) {
			p.service = l.service
		}
	}
	if learned := r.latency[latencyKey{model, s.Provider, "e2e"}].seconds; learned > 0 {
		p.service = learned
	}
	p.work = 1 + float64(depth)/max(1, concurrency) + added/max(ready, running)
	p.idle = p.idle && added == 0
	return p
}

// A missing service sample uses the median of the observed peers. Completion
// already includes first-token time. New bookings since the report add work.
func completionTimes(peers []readyPeer) {
	samples := make([]float64, 0, len(peers))
	for _, p := range peers {
		if p.service > 0 {
			samples = append(samples, p.service)
		}
	}
	fallback := 3.0
	if n := len(samples); n > 0 {
		slices.Sort(samples)
		fallback = (samples[(n-1)/2] + samples[n/2]) / 2
	}
	for i, p := range peers {
		if p.service == 0 {
			p.service = fallback
		}
		peers[i].wait = max(p.wait, p.service*p.work)
	}
}

// Use a weighted draw within the fastest band. For a synchronous response
// forecasts within ten percent are comparable and idle peers take precedence.
func pickPeer(peers []readyPeer, completion bool) int64 {
	if completion {
		completionTimes(peers)
	}
	limit := math.Inf(1)
	for _, p := range peers {
		limit = min(limit, p.wait)
	}
	if completion {
		limit *= 1.1
	} else {
		limit += 1e-9
	}
	var weight float64
	var best readyPeer
	for _, p := range peers {
		if p.wait > limit || (best.idle && !p.idle) {
			continue
		}
		if p.idle && !best.idle {
			weight = 0
		}
		weight += p.weight
		if weight == p.weight || rand.Float64()*weight < p.weight {
			best = p
		}
	}
	return best.id
}

// This ordering applies to the immediate reservation only. A request that
// waits keeps its complete provider scope and is reevaluated on fresh capacity.
func (r *Registry) immediateProviders(providers []int64, model string, tokens int, preferred int64, request PeerRouting, permit *BenchmarkReservation) []int64 {
	if len(providers) < 2 || permit != nil || r.planner.mode == "simple" {
		return providers
	}
	var local [4]readyPeer
	peers := local[:0]
	shortfall := math.MaxInt
	for _, id := range providers {
		s, lane := r.bestWarmLocked([]int64{id}, model, tokens, 0, nil)
		if s == nil || lane.shortfall > shortfall {
			continue
		}
		if lane.shortfall < shortfall {
			shortfall = lane.shortfall
			peers = peers[:0]
		}
		if lane.waiting == 0 {
			peers = append(peers, readyPeer{id: id})
		}
	}
	// Only equally fitting, available peers need a forecast to break the tie.
	if len(peers) < 2 {
		return providers
	}
	request.Completion = request.Completion && !request.MultipleModels && r.planner.ettft
	for i, peer := range peers {
		peers[i] = r.forecast(r.sessions[peer.id], model, preferred, request)
	}
	return []int64{pickPeer(peers, request.Completion)}
}
