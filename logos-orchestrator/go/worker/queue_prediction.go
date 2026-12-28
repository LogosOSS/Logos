package worker

import (
	"math"
	"math/rand/v2"
)

// ColdStart distinguishes loading a model from waking a sleeping lane.
func (s Readiness) ColdStart() bool { return s.Tier == "cold" || s.Tier == "cold_reclaim" }

// A shared queue remembers the predicted tier independently of the worker
// that eventually accepts the request. Completion only ranks immediate peers.
func (r *Registry) coldQueuePrediction(model string, w *warmWaiter) bool {
	best, ties, cold := math.Inf(1), 0, true
	for _, id := range w.providers {
		estimate, ok := w.peers.QueueEstimates[id]
		if w.peers.QueueEstimates == nil {
			estimate, ok = r.estimateLocked(id, model, w.peers.PromptTokens)
		}
		if !ok {
			continue
		}
		wait := estimate.Seconds
		if r.planner.mode == "simple" || !r.planner.ettft {
			wait = 0
		}
		if r.planner.mode != "simple" && w.peers.MultipleModels {
			wait = min(wait, 60)
			if id == w.preferred && estimate.Tier == "warm" {
				wait -= 15
			}
		}
		if wait > best+1e-9 {
			continue
		}
		if wait < best-1e-9 {
			best = wait
			ties = 0
		}
		ties++
		if ties == 1 || rand.IntN(ties) == 0 {
			w.predictedProvider = id
			cold = estimate.ColdStart()
		}
	}
	return cold
}
