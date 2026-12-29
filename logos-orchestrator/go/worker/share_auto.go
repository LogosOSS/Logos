package worker

import (
	"context"
	"errors"
	"log"
	"sync"
	"time"
)

// shareSettle is how long the automatic sharing waits after a trigger, so that a worker that just connected finishes its start.
var shareSettle = 5 * time.Second

// shareKey names one node that takes the configuration of one model from one source node.
type shareKey struct {
	Source int64
	Model  string
	Target int64
}

// shareFailures remembers why the automatic sharing could not give a configuration to a node, until it succeeds.
type shareFailures struct {
	mu   sync.Mutex
	text map[shareKey]string
}

func (f *shareFailures) note(key shareKey, text string) (changed bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.text == nil {
		f.text = map[shareKey]string{}
	}
	changed = f.text[key] != text
	f.text[key] = text
	return changed
}

// shareFailure is the reason of the last failed automatic attempt for a node, empty if there is none.
func (r *Registry) shareFailure(key shareKey) string {
	if r == nil {
		return ""
	}
	r.shareFailed.mu.Lock()
	defer r.shareFailed.mu.Unlock()
	return r.shareFailed.text[key]
}

func (r *Registry) clearShareFailure(key shareKey) {
	if r == nil {
		return
	}
	r.shareFailed.mu.Lock()
	defer r.shareFailed.mu.Unlock()
	delete(r.shareFailed.text, key)
}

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

// shareScope says which nodes caused the next pass of the automatic sharing. A pass looks at what these nodes could give
// to other nodes and what other nodes could give to them, and leaves the rest alone. All covers every node.
type shareScope struct {
	All   bool
	Nodes map[int64]bool
}

func (s shareScope) covers(id int64) bool { return s.All || s.Nodes[id] }

// shareQueue collects the scope of the triggers that come before a pass.
type shareQueue struct {
	mu    sync.Mutex
	scope shareScope
}

func (q *shareQueue) add(nodes []int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(nodes) == 0 {
		q.scope.All = true
		return
	}
	if q.scope.Nodes == nil {
		q.scope.Nodes = map[int64]bool{}
	}
	for _, id := range nodes {
		q.scope.Nodes[id] = true
	}
}

func (q *shareQueue) take() shareScope {
	q.mu.Lock()
	defer q.mu.Unlock()
	scope := q.scope
	q.scope = shareScope{}
	return scope
}

// requestAutoShare asks for a pass of the automatic sharing for the given nodes, or for every node if there are none.
// Triggers that come close together make one pass.
func (r *Registry) requestAutoShare(nodes ...int64) {
	if r == nil {
		return
	}
	r.shareQueue.add(nodes)
	select {
	case r.shareKick <- struct{}{}:
	default:
	}
}

// RunAutoShare runs the automatic sharing after each trigger until the context ends.
func (r *Registry) RunAutoShare(ctx context.Context, run func(context.Context, shareScope)) {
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
		run(ctx, r.shareQueue.take())
	}
}

// AutoShare gives the configuration of each calibrated model to the nodes that fit. It takes a node only if the node has the
// same platform and enough GPUs, is not reserved, has no settings for the model, and no admin removed it. The worker of the
// node must be connected, so a node that is offline waits for a later pass. A node whose worker refuses the settings is removed and
// keeps the reason for the list. Other failures, such as a lost connection, are tried again in a later pass.
// Only the nodes of the scope take part, as the giving or the taking node. The cheap checks come first: a model with no
// node left to take it costs no read of its calibration.
func (o Operations) AutoShare(ctx context.Context, scope shareScope) {
	if err := o.Store.pruneShares(ctx); err != nil {
		log.Printf("automatic sharing: remove the decisions of models that a node no longer has: %v", err)
	}
	sources, err := o.Store.shareSources(ctx)
	if err != nil {
		log.Printf("automatic sharing: list the models: %v", err)
		return
	}
	targets := map[int64]shareTarget{}
	for _, ref := range sources {
		providers, err := o.Store.shareProviders(ctx, ref.Provider, ref.Model)
		states, err2 := o.Store.shareStates(ctx, ref.Provider, ref.Model)
		if err != nil || err2 != nil {
			log.Printf("automatic sharing: read the nodes of %q: %v %v", ref.Model, err, err2)
			continue
		}
		var open []shareProvider
		for _, p := range providers {
			if states[p.ID] == "" && !p.Reserved && !p.HasConfig && (scope.covers(ref.Provider) || scope.covers(p.ID)) {
				open = append(open, p)
			}
		}
		if len(open) == 0 {
			continue
		}
		src, err := o.Store.shareSource(ctx, ref.Provider, ref.Model)
		if err != nil {
			continue
		}
		proof, reason := shareProofFor(ref.Model, src.Platform, src.Profile)
		if reason != "" {
			continue
		}
		for _, p := range open {
			target, known := targets[p.ID]
			if !known {
				target = o.shareTargetOf(ctx, p)
				targets[p.ID] = target
			}
			if !target.Online || checkShare(proof, target).Status != shareFits {
				continue
			}
			key := shareKey{ref.Provider, ref.Model, p.ID}
			// An admin may have removed the node since the list was read: look again where nobody else decides.
			unlock := o.lockShares()
			current, readErr := o.Store.shareStates(ctx, ref.Provider, ref.Model)
			if readErr != nil || current[p.ID] != "" {
				unlock()
				continue
			}
			err := o.applyShare(ctx, ref.Provider, ref.Model, p.ID, nil, true)
			unlock()
			if errors.Is(err, errOwnSettings) {
				continue
			}
			if err == nil {
				if err := o.Store.audit(ctx, "provider.config_shared", ref.Provider, nil, map[string]any{"model": ref.Model, "targets": []int64{p.ID}, "automatic": true}); err != nil {
					log.Printf("automatic sharing: audit %q to provider %d: %v", ref.Model, p.ID, err)
				}
				continue
			}
			if ctx.Err() != nil {
				continue
			}
			if o.Registry != nil && o.Registry.shareFailed.note(key, err.Error()) {
				log.Printf("automatic sharing: configuration of %q from provider %d to provider %d: %q", ref.Model, ref.Provider, p.ID, err.Error())
			}
			// A node that refuses the settings is removed, so that the passes do not repeat the same refusal. An admin adds it later.
			var refused shareRefused
			if errors.As(err, &refused) {
				if err := o.Store.setShare(ctx, ref.Provider, ref.Model, p.ID, "excluded", nil); err != nil {
					log.Printf("automatic sharing: remove provider %d for %q: %v", p.ID, ref.Model, err)
				}
			}
		}
	}
}

// pruneShares removes the decisions for a model that its source node no longer has a configuration for.
func (p Postgres) pruneShares(ctx context.Context) error {
	_, err := p.DB.ExecContext(ctx, `DELETE FROM node_model_shares s WHERE NOT EXISTS(
	SELECT 1 FROM node_model_config c WHERE c.provider_id=s.source_provider_id AND c.model_name=s.model_name)
	AND s.source_provider_id<>s.target_provider_id`)
	return err
}
