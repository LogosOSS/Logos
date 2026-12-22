package inference

import (
	"math"
	"math/rand/v2"
	"time"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

const correctionStrength = 1.5

// Only multi-model correction caps at a minute. A single model compares true wait.
func correctedWeight(weight, span, seconds float64, multiple bool) float64 {
	if !multiple {
		return -seconds
	}
	return weight - correctionStrength*span*min(1.0, max(0.0, seconds)/60.0)
}

func preferSimple(d, current deployment, ready, currentReady bool) bool {
	if ready != currentReady {
		return ready
	}
	if d.provider != current.provider {
		return d.provider < current.provider
	}
	return d.model < current.model
}

func (a *API) routingReadiness(d deployment, now time.Time, estimate func(int64, string) (worker.Readiness, bool)) (worker.Readiness, bool) {
	switch d.kind {
	case "logosnode":
		return estimate(d.provider, d.name)
	case "cloud":
		seconds, available := 0.3, true
		if d.azureRoute != "" {
			seconds, available = a.azure.wait(azureTarget{d.provider, d.azureRoute}, now)
		}
		return worker.Readiness{Seconds: seconds, Tier: "warm"}, available
	default:
		return worker.Readiness{}, false
	}
}

type scoredChoice struct {
	index         int
	score, weight float64
}

// Anchor ties at the highest score so a chain of near-equal scores cannot
// widen the tie zone. Exact equality also admits matching infinities.
func drawChoice(choices []scoredChoice, best float64) int {
	index, total := -1, 0.0
	for _, c := range choices {
		if c.score != best && math.Abs(c.score-best) >= 1e-9 {
			continue
		}
		total += c.weight
		if index < 0 || rand.Float64()*total < c.weight {
			index = c.index
		}
	}
	return index
}

type modelRanking struct {
	simple, ettft bool
	span          float64
	weights       map[int64]float64
}

func (a *API) ranking(ranked []classification.Candidate) modelRanking {
	simple, ettft := a.Workers.AutomaticRouting()
	weights := make(map[int64]float64, len(ranked))
	low, high := 0., 0.
	if len(ranked) > 0 {
		low, high = ranked[0].Weight, ranked[0].Weight
	}
	for _, m := range ranked {
		weights[m.ModelID] = m.Weight
		low, high = min(low, m.Weight), max(high, m.Weight)
	}
	span := max(high-low, 0.2*max(math.Abs(high), math.Abs(low)), 1)
	return modelRanking{simple, ettft, span, weights}
}

func (r modelRanking) choice(i int, d deployment, state worker.Readiness, preferred int64) scoredChoice {
	score := r.weights[d.model]
	multiple := len(r.weights) > 1
	if r.ettft {
		score = correctedWeight(score, r.span, state.Seconds, multiple)
	}
	// A warm prefix is worth a quarter of the multi-model correction horizon.
	if multiple && state.Tier == "warm" && d.kind == "logosnode" && preferred > 0 && preferred == d.provider {
		score += r.span * correctionStrength * 0.25
	}
	gpuWeight := state.GPUWeight
	if gpuWeight <= 0 {
		gpuWeight = 100
	}
	return scoredChoice{i, score, gpuWeight}
}

func (a *API) bestReadyModel(all []deployment, ranked []classification.Candidate, policy policy, estimate func(int64, string) (worker.Readiness, bool)) deployment {
	if len(ranked) == 0 {
		return deployment{}
	}
	ranking := a.ranking(ranked)
	best, bestReady := math.Inf(-1), false
	var chosen deployment
	var choices []scoredChoice
	if !ranking.simple {
		choices = make([]scoredChoice, 0, len(all))
	}
	now := time.Now()
	for i, d := range all {
		weight, ok := ranking.weights[d.model]
		if !ok || !policy.allows(d) {
			continue
		}
		state, available := a.routingReadiness(d, now, estimate)
		if !available {
			continue
		}
		if ranking.simple {
			ready := state.Tier == "warm"
			if weight > best || weight == best && preferSimple(d, chosen, ready, bestReady) {
				best, bestReady, chosen = weight, ready, d
			}
			continue
		}
		c := ranking.choice(i, d, state, policy.affinity[d.model])
		if !math.IsNaN(c.score) {
			best = max(best, c.score)
			choices = append(choices, c)
		}
	}
	if selected := drawChoice(choices, best); selected >= 0 {
		return all[selected]
	}
	return chosen
}
