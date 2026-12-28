package worker

import (
	"context"
	"log"
	"time"
)

// shareSettle is how long the automatic sharing waits after a trigger, so that a worker that just connected finishes its start.
var shareSettle = 5 * time.Second

type shareSourceRef struct {
	Provider int64
	Model    string
}

// shareSources lists every model that a node has configured and calibrated, except those that the node took from another node.
func (p Postgres) shareSources(ctx context.Context) ([]shareSourceRef, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT c.provider_id,c.model_name FROM node_model_config c
	JOIN model_profiles p ON p.provider_id=c.provider_id AND p.model_name=c.model_name AND p.calibration_id IS NOT NULL
	JOIN providers v ON v.id=c.provider_id AND v.provider_type='logosnode'
	WHERE NOT EXISTS(SELECT 1 FROM node_model_shares s WHERE s.target_provider_id=c.provider_id AND s.model_name=c.model_name AND s.state='shared')
	ORDER BY c.provider_id,c.model_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []shareSourceRef
	for rows.Next() {
		var v shareSourceRef
		if err = rows.Scan(&v.Provider, &v.Model); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// requestAutoShare asks for a pass of the automatic sharing. Triggers that come close together make one pass.
func (r *Registry) requestAutoShare() {
	select {
	case r.shareKick <- struct{}{}:
	default:
	}
}

// RunAutoShare runs the automatic sharing after each trigger until the context ends.
func (r *Registry) RunAutoShare(ctx context.Context, run func(context.Context)) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.shareKick:
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(shareSettle):
		}
		run(ctx)
	}
}

// AutoShare gives the configuration of each calibrated model to the nodes that fit. It takes a node only if the node has the
// same platform and enough GPUs, is not reserved, has no configuration for the model, and no admin removed it. The worker of the
// node must be connected, so a node that is offline waits for a later pass.
func (o Operations) AutoShare(ctx context.Context) {
	sources, err := o.Store.shareSources(ctx)
	if err != nil {
		log.Printf("automatic sharing: list the models: %v", err)
		return
	}
	for _, ref := range sources {
		src, err := o.Store.shareSource(ctx, ref.Provider, ref.Model)
		if err != nil {
			continue
		}
		proof, reason := shareProofFor(ref.Model, src.Platform, src.Profile)
		if reason != "" {
			continue
		}
		providers, err := o.Store.shareProviders(ctx, ref.Provider, ref.Model)
		states, err2 := o.Store.shareStates(ctx, ref.Provider, ref.Model)
		if err != nil || err2 != nil {
			log.Printf("automatic sharing: read the nodes of %q: %v %v", ref.Model, err, err2)
			continue
		}
		for _, p := range providers {
			if states[p.ID] != "" || p.Reserved || p.HasConfig {
				continue
			}
			target := o.shareTargetOf(ctx, p)
			if !target.Online || checkShare(proof, target).Status != shareFits {
				continue
			}
			if err := o.applyShare(ctx, ref.Provider, ref.Model, p.ID, nil); err != nil && ctx.Err() == nil {
				log.Printf("automatic sharing: configuration of %q from provider %d to provider %d: %v", ref.Model, ref.Provider, p.ID, err)
			}
		}
	}
}
