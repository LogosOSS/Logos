package worker

import (
	"context"
	"fmt"
	"log"
	"time"
)

// RunPinChecks reads the saved settings even for offline workers. Invalid
// arguments can stop a worker before it has a calibration verdict to report.
// This local check runs independently of the daily Hub lookup.
func (u *RemoteCodeUpdates) RunPinChecks(ctx context.Context) {
	if u.web == "" || u.secret == "" {
		return
	}
	for ctx.Err() == nil {
		delay := 5 * time.Minute
		if err := u.checkPins(ctx); err != nil && ctx.Err() == nil {
			log.Print("Could not check or notify all custom code settings. Retrying in 30 seconds.")
			delay = 30 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// Read the persisted inbox first. A save can finish after we read the settings
// but before the notice arrives. The next scan closes it, even after a restart.
func (u *RemoteCodeUpdates) checkPins(ctx context.Context) error {
	open, err := u.store.OpenPinNotices(ctx)
	if err != nil {
		return err
	}
	entries, err := u.store.RemoteCodeEntries(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, entry := range entries {
		if len(entry.pinErrors()) == 0 {
			continue
		}
		if !open[entry.ConfigID] && !u.announceInvalidPin(ctx, entry) {
			failed++
		}
		delete(open, entry.ConfigID)
	}
	for id := range open {
		if !u.post(ctx, "/resolve-config", "", map[string]any{"config_id": id}) {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("failed to reconcile %d custom code notifications", failed)
	}
	return ctx.Err()
}

func (u *RemoteCodeUpdates) announceInvalidPin(ctx context.Context, entry RemoteEntry) bool {
	key := fmt.Sprintf("trust-remote-code-config:%d:%s:%d", entry.Provider, entry.Model, entry.ConfigID)
	node := u.node(entry.Provider)
	return u.publish(ctx, key, remoteRequired,
		entry.Model+" needs a reviewed commit on worker "+node,
		"The worker cannot load this model. Select Review model to check the code and approve a specific commit.",
		map[string]any{"provider_id": entry.Provider, "node": node, "model": entry.Model, "config_id": entry.ConfigID})
}

// Calibration notices use the same notification type but have no configuration ID.
func (p Postgres) OpenPinNotices(ctx context.Context) (map[int64]bool, error) {
	rows, err := p.DB.QueryContext(ctx, `SELECT payload->>'config_id' FROM notifications
		WHERE source='orchestrator' AND type='trust_remote_code_required' AND NOT resolved
		AND jsonb_typeof(payload->'config_id')='number'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	open := make(map[int64]bool)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		open[id] = true
	}
	return open, rows.Err()
}
