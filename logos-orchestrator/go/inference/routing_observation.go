package inference

import (
	"math"

	"logos.local/orchestrator/worker"
)

// Keep the snapshot independent of the model catalog. The web service resolves
// display names on demand and uses the actual dispatch for the chosen IDs.
type routeCandidate struct {
	Model    int64    `json:"model_id"`
	Provider int64    `json:"provider_id"`
	Kind     string   `json:"provider_type"`
	State    string   `json:"state"`
	Depth    int      `json:"queue_depth"`
	Wait     *float64 `json:"expected_wait_s"`
}

type routingObservation struct {
	model, provider     int64
	priority            string
	workflow            sloAttribution
	enqueued, scheduled int
	candidates          []routeCandidate
}

func (a *API) observeQueue(choices []deployment) routingObservation {
	if len(choices) == 0 {
		return routingObservation{}
	}
	first := choices[0]
	total, _ := a.Workers.QueueDepth(first.name)
	// The live feed shows the initial target while waiting for capacity.
	// The selected provider replaces it when a worker is actually reserved.
	return routingObservation{model: first.model, provider: first.provider, priority: first.priority.Label(), workflow: first.workflow, enqueued: total}
}

func (r *routingObservation) capture(choices []deployment, estimates map[int64]worker.Readiness, depth int) {
	r.candidates = make([]routeCandidate, 0, len(choices))
	for _, d := range choices {
		c := routeCandidate{Model: d.model, Provider: d.provider, Kind: d.kind, Depth: depth, State: "unavailable"}
		if e, ok := estimates[d.provider]; ok {
			c.State = e.Tier
			if !math.IsNaN(e.Seconds) && !math.IsInf(e.Seconds, 0) {
				c.Wait = &e.Seconds
			}
		}
		r.candidates = append(r.candidates, c)
	}
}
