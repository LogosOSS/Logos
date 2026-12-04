package worker

import (
	"context"
	"maps"
	"slices"
	"time"

	"logos.local/orchestrator/identity"
)

// Restrict every announcement to local deployments currently accessible to the caller.
func (p Postgres) WarmupProviders(ctx context.Context, key int, model string) ([]int64, error) {
	rows, err := p.DB.QueryContext(ctx, identity.EffectiveDeploymentsSQL+`SELECT DISTINCT g.provider_id FROM effective_deployments g
 JOIN models m ON m.id=g.model_id JOIN providers p ON p.id=g.provider_id WHERE m.name=$2 AND p.provider_type='logosnode'
 ORDER BY g.provider_id`, key, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

type warmHint struct {
	until     time.Time
	providers []int64
}

func (r *Registry) Announce(model string, providers []int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ColdGuards == nil || r.coldDisabled {
		return false
	}
	if len(providers) == 0 {
		return true
	}
	if r.hints == nil {
		r.hints = map[string]warmHint{}
	}
	now := time.Now()
	maps.DeleteFunc(r.hints, func(_ string, h warmHint) bool { return !now.Before(h.until) })
	r.hints[model] = warmHint{now.Add(300 * time.Second), slices.Clone(providers)}
	r.considerHintLocked(model)
	return true
}
func (r *Registry) considerHintLocked(model string) {
	h, ok := r.hints[model]
	if !ok {
		return
	}
	if !time.Now().Before(h.until) {
		delete(r.hints, model)
		return
	}
	// Real queued work has precedence over speculative use of the same memory.
	if len(r.warmQueue) > 0 {
		return
	}
	for _, id := range h.providers {
		s, err := r.active(id)
		if err != nil {
			continue
		}
		if slices.ContainsFunc(s.warm.lanes, func(l warmLane) bool { return l.model == model }) {
			delete(r.hints, model)
			return
		}
	}
	r.startColdLocked(model, &warmWaiter{ctx: context.Background(), providers: h.providers})
}
func (r *Registry) hintWantsLocked(p *coldProposal, provider int64) bool {
	h, ok := r.hints[p.model]
	return ok && time.Now().Before(h.until) && slices.Contains(h.providers, provider) && len(r.warmQueue) == 0
}
