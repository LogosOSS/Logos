package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"unicode"

	"github.com/lib/pq"
)

type CapabilityStore interface {
	SyncCapabilities(context.Context, int64, []string) error
}

// SyncCapabilities updates a provider's catalog links in one transaction.
// Catalog names are not unique in the schema. Lock newly announced names in
// order so simultaneous announcements by different nodes share a model row.
func (p Postgres) SyncCapabilities(ctx context.Context, id int64, names []string) error {
	tx, err := p.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var provider int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM providers WHERE id=$1 AND provider_type='logosnode' FOR NO KEY UPDATE", id).Scan(&provider); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO logosnode_provider_keys(provider_id) VALUES($1) ON CONFLICT(provider_id) DO NOTHING", id); err != nil {
		return err
	}
	permitted := make([]string, 0, len(names))
	for _, name := range names {
		if strings.TrimSpace(name) != "" && strings.IndexFunc(name, unicode.IsControl) < 0 {
			permitted = append(permitted, name)
		}
	}
	slices.Sort(permitted)
	permitted = slices.Compact(permitted)
	if _, err := tx.ExecContext(ctx, `DELETE FROM model_provider mp USING models m WHERE mp.model_id=m.id AND mp.provider_id=$1 AND NOT(m.name=ANY($2::text[]))`, id, pq.Array(permitted)); err != nil {
		return err
	}
	for _, name := range permitted {
		var model int64
		// Prefer a model already linked to this provider when historical data
		// contains multiple catalog rows with the same name.
		err := tx.QueryRowContext(ctx, `SELECT m.id FROM models m
    JOIN model_provider mp ON mp.model_id=m.id WHERE m.name=$1 AND mp.provider_id=$2 LIMIT 1`, name, id).Scan(&model)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", name); err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, "SELECT id FROM models WHERE name=$1 ORDER BY id LIMIT 1", name).Scan(&model)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, `INSERT INTO models(name,weight_latency,weight_accuracy,weight_cost,weight_quality,tags,description)
   VALUES($1,0,0,0,0,'','') RETURNING id`, name).Scan(&model)
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO model_provider(provider_id,model_id) VALUES($1,$2) ON CONFLICT DO NOTHING", id, model); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// A per-provider lock serializes database side effects across reconnects.
// The newer session always gets to publish its own state last.
func (r *Registry) persistCapabilities(s *session) {
	if r.Capabilities == nil {
		return
	}
	// Occupancy reports leave the catalog unchanged. Keep the stream reader
	// out of other providers' database transactions on a shared lock stripe.
	r.mu.Lock()
	synced := s.catalogSynced || r.sessions[s.Provider] != s
	r.mu.Unlock()
	if synced {
		return
	}
	r.modelUpdates.RLock()
	defer r.modelUpdates.RUnlock()
	gate := &r.syncLocks[uint64(s.Provider)%uint64(len(r.syncLocks))]
	gate.Lock()
	defer gate.Unlock()
	r.mu.Lock()
	if r.sessions[s.Provider] != s || s.catalogSynced {
		r.mu.Unlock()
		return
	}
	names := s.Capabilities
	r.mu.Unlock()
	if err := r.Capabilities.SyncCapabilities(s.life, s.Provider, names); err != nil {
		if s.life.Err() == nil {
			log.Print(fmt.Errorf("update provider %d capabilities: %w", s.Provider, err))
		}
		return
	}
	r.mu.Lock()
	s.catalogSynced = slices.Equal(s.Capabilities, names)
	r.mu.Unlock()
}
