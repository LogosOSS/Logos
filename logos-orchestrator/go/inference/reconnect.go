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
	preferred := ""
	if execute && len(ranked) > 0 {
		preferred = a.recordPreferredDemand(all, ranked[0].ModelID, p)
	}
	promptTokens := promptEstimate(payload)
	pick := func() deployment {
		return a.bestReadyModel(all, ranked, p, func(provider int64, model string) (worker.Readiness, bool) {
			return a.Workers.Estimate(provider, model, promptTokens)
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
	if preferred != "" && selected.model != ranked[0].ModelID {
		// Cloud admission is immediate. A local fallback may still time out.
		if selected.kind == "cloud" {
			a.recordLatentDemand(preferred)
		} else {
			selected.latentDemand = preferred
		}
	}
	return selected, nil
}
