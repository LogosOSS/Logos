package inference

import (
	"logos.local/orchestrator/worker"
	"net/http"
	"strconv"
)

// Take the estimate before queueing. A request that had to start an engine
// will see a ready lane at dispatch, even if it originally selected a cold one.
func (a *API) readiness(providers []int64, model string, prompt int) map[int64]worker.Readiness {
	observed := make(map[int64]worker.Readiness, len(providers))
	for _, provider := range providers {
		if state, ok := a.Workers.Estimate(provider, model, prompt); ok {
			observed[provider] = state
		}
	}
	return observed
}
func decisionHeaders(h http.Header, state worker.Readiness) {
	if state.Tier == "" {
		return
	}
	h.Set("X-Logos-ETTFT-Ms", strconv.FormatFloat(state.Seconds*1000, 'f', 0, 64))
	h.Set("X-Logos-ETTFT-Tier", state.Tier)
	h.Set("X-Logos-Warmth-State", strconv.Itoa(state.Warmth))
}

type queuePrediction struct {
	state    worker.Readiness
	provider string
	rerouted bool
}

// Use decision-time estimates for headers and accuracy. Authorization,
// dispatch, quotas and settlement remain bound to the granted lease.
func predictionFor(lease *worker.WarmLease, actual string, choices []deployment, estimates map[int64]worker.Readiness) queuePrediction {
	id := lease.PredictedProvider
	if id != 0 && id != lease.Provider {
		for _, d := range choices {
			if d.provider == id {
				return queuePrediction{estimates[id], d.providerName, true}
			}
		}
	}
	state, ok := estimates[lease.Provider]
	return queuePrediction{state, actual, !ok && len(estimates) > 0}
}
