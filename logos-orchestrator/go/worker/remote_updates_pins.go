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
	var sent map[string]bool
	for ctx.Err() == nil {
		next, err := u.checkPins(ctx, sent)
		sent = next
		delay := 5 * time.Minute
		if err != nil && ctx.Err() == nil {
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

func (u *RemoteCodeUpdates) checkPins(ctx context.Context, sent map[string]bool) (map[string]bool, error) {
	entries, err := u.store.RemoteCodeEntries(ctx)
	if err != nil {
		return sent, err
	}
	// Keep only current problems. The webservice also deduplicates by row
	// across restarts and when the reply to a successful delivery is lost.
	current := make(map[string]bool)
	failed := 0
	for _, entry := range entries {
		if ctx.Err() != nil {
			return current, ctx.Err()
		}
		if len(entry.pinErrors()) == 0 {
			continue
		}
		key := fmt.Sprintf("trust-remote-code-config:%d:%s:%d", entry.Provider, entry.Model, entry.ConfigID)
		if sent[key] || current[key] || u.announceInvalidPin(ctx, key, entry) {
			current[key] = true
		} else {
			failed++
		}
	}
	if failed > 0 {
		return current, fmt.Errorf("failed to deliver %d custom code notifications", failed)
	}
	return current, nil
}

func (u *RemoteCodeUpdates) announceInvalidPin(ctx context.Context, key string, entry RemoteEntry) bool {
	node := u.node(entry.Provider)
	return u.publish(ctx, key, remoteRequired,
		entry.Model+" needs a reviewed commit on worker "+node,
		"In Extra arguments, remove --trust-remote-code or set --revision and --code-revision to the same reviewed 40-character commit hash.",
		map[string]any{"provider_id": entry.Provider, "node": node, "model": entry.Model})
}
