package inference

import (
	"context"
	"net/http"

	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/worker"
)

func (a *API) awaitConnection(ctx context.Context, deployments []deployment, payload map[string]any, needStatus bool) *fault {
	targets := make([]worker.WorkerModel, 0, len(deployments))
	for _, d := range deployments {
		if d.kind == "logosnode" {
			targets = append(targets, worker.WorkerModel{Provider: d.provider, Model: d.name})
		}
	}
	timeout := requestTimeout(payload["timeout_s"])
	if timeout == 0 {
		timeout = a.QueueTimeout
	}
	if !a.Workers.WaitForConnection(ctx, targets, timeout, needStatus) {
		return &fault{http.StatusNotFound, "No available model deployments for this key"}
	}
	return nil
}

// Only wait on permitted local candidates when classification found no
// immediately usable deployment. Cloud requests never depend on a reconnect.
func (a *API) automaticDeployment(ctx context.Context, all []deployment, ranked []classification.Candidate, p policy, payload map[string]any, execute bool) (deployment, *fault) {
	promptTokens := promptEstimate(payload)
	pick := func() deployment {
		return bestReadyModel(all, ranked, p, func(provider int64, model string) (float64, bool) {
			state, ok := a.Workers.Estimate(provider, model, promptTokens)
			return state.Seconds, ok
		})
	}
	selected := pick()
	if selected.model == 0 && execute {
		allowed := make(map[int64]bool, len(ranked))
		for _, candidate := range ranked {
			allowed[candidate.ModelID] = true
		}
		var eligible []deployment
		for _, d := range all {
			if allowed[d.model] && p.allows(d) {
				eligible = append(eligible, d)
			}
		}
		if problem := a.awaitConnection(ctx, eligible, payload, true); problem != nil {
			return deployment{}, problem
		}
		selected = pick()
	}
	if selected.model == 0 {
		return deployment{}, &fault{http.StatusServiceUnavailable, "No eligible deployment is ready for this request"}
	}
	return selected, nil
}
