package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"logos.local/worker/settings"
)

func retryBootstrap(ctx context.Context, resource string, load func() error) error {
	for delay := 5 * time.Second; ; delay = min(delay*2, time.Minute) {
		if err := load(); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		} else {
			log.Printf("Waiting for %s from Logos: %v", resource, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func syncRevision(body map[string]any) (int, error) {
	if body["revision"] == nil {
		return 0, nil
	}
	n, ok := nodeInt(body["revision"])
	if !ok {
		return 0, errors.New("revision must be an integer")
	}
	return n, nil
}

func (e *laneEngine) syncBootstrap(ctx context.Context, cfg bridgeConfig) error {
	if !e.cfg.Logos.Enabled {
		e.mu.Lock()
		e.refreshKeysLocked()
		e.seedConfiguredLocked()
		e.mu.Unlock()
		return nil
	}
	yamlEntries := slices.Clone(e.cfg.Entries)
	if err := retryBootstrap(ctx, "node-config", func() error {
		body, _, err := cfg.corePost(ctx, "node-config", nil)
		if err != nil {
			return err
		}
		rows, err := nodeEntries(body["entries"])
		if err != nil {
			return err
		}
		if imported, _ := body["yaml_imported"].(bool); !imported && len(rows) == 0 {
			reply, _, err := cfg.corePost(ctx, "node-config/import", map[string]any{"entries": yamlEntries})
			if err != nil {
				return err
			}
			if warnings, ok := reply["warnings"].([]any); ok {
				for _, warning := range warnings {
					log.Print("Importing config.yml: ", warning)
				}
			}
			body, _, err = cfg.corePost(ctx, "node-config", nil)
			if err != nil {
				return err
			}
			rows, err = nodeEntries(body["entries"])
			if err != nil {
				return err
			}
		}
		rev, err := syncRevision(body)
		if err != nil {
			return err
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.applyConfigLocked(rows, rev, true)
		return nil
	}); err != nil {
		return err
	}

	if err := retryBootstrap(ctx, "node-settings", func() error {
		body, code, err := cfg.corePost(ctx, "node-settings", nil)
		if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
			return nil
		}
		if err != nil {
			return err
		}
		values, ok := body["settings"].(map[string]any)
		if !ok {
			return errors.New("Logos node-settings response has no settings mapping")
		}
		if imported, _ := body["yaml_imported"].(bool); !imported {
			if _, _, err := cfg.corePost(ctx, "node-settings/import", map[string]any{"settings": e.cfg.NodeSettings}); err != nil {
				return err
			}
			body, _, err = cfg.corePost(ctx, "node-settings", nil)
			if err != nil {
				return err
			}
			values, ok = body["settings"].(map[string]any)
			if !ok {
				return errors.New("Logos node-settings response has no settings mapping")
			}
		}
		rev, err := syncRevision(body)
		if err != nil {
			return err
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.applySettingsLocked(values, rev)
		return nil
	}); err != nil {
		return err
	}

	return retryBootstrap(ctx, "model-profiles", func() error {
		e.mu.Lock()
		e.refreshKeysLocked()
		fields := e.keyFieldsLocked()
		e.mu.Unlock()
		body, _, err := cfg.corePost(ctx, "model-profiles", fields)
		if err != nil {
			return err
		}
		rows, ok := body["profiles"].(map[string]any)
		if !ok {
			return errors.New("Logos model-profiles response has no profiles mapping")
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.syncProfilesLocked(rows)
		e.seedConfiguredLocked()
		e.changedLocked()
		return nil
	})
}

func (e *laneEngine) seedConfiguredLocked() {
	for _, model := range e.cfg.Logos.Configured {
		e.overlayLocked(model)
	}
	if len(e.cfg.StaticLanes) == 0 && len(e.cfg.Lanes) == 0 {
		e.cfg.Logos.Capabilities = []string{}
		e.announceLocked()
	}
}

func (e *laneEngine) syncCommand(ctx context.Context, action string, p map[string]any) (any, bool, error) {
	fail := func(err error) (any, bool, error) {
		return map[string]any{"ok": false, "error": err.Error()}, true, nil
	}
	switch action {
	case "validate_node_config":
		problems := validateNodeEntries(p["entries"])
		out := map[string]any{"ok": len(problems) == 0, "errors": problems}
		if len(problems) > 0 {
			out["error"] = strings.Join(problems, "; ")
		}
		return out, true, nil
	case "sync_model_profiles":
		rows, ok := p["profiles"].(map[string]any)
		if !ok {
			return fail(errors.New("'profiles' must be a mapping"))
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		changed := e.syncProfilesLocked(rows)
		if len(changed) > 0 {
			e.changedLocked()
		}
		return map[string]any{"ok": true, "replaced": changed}, true, nil
	case "sync_node_config", "sync_node_settings":
	default:
		return nil, false, nil
	}
	revision, err := syncRevision(p)
	if err != nil {
		return fail(err)
	}
	var entries []settings.ModelEntry
	var values map[string]any
	if action == "sync_node_config" {
		entries, err = nodeEntries(p["entries"])
		if err != nil {
			return fail(err)
		}
	} else {
		var ok bool
		values, ok = p["settings"].(map[string]any)
		if !ok {
			return fail(errors.New("Logos node-settings response has no settings mapping"))
		}
	}
	if action == "sync_node_config" {
		e.fetchRemovedOverrides(ctx, entries, revision)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	current, pending := e.configRevision, &e.pendingNodeConfig
	if action == "sync_node_settings" {
		current, pending = e.settingsRevision, &e.pendingNodeSettings
	}
	out := map[string]any{"ok": true, "applied": false, "revision": current}
	if revision <= current {
		return out, true, nil
	}
	if e.calibrating {
		prior, _ := syncRevision(*pending)
		if *pending == nil || revision > prior {
			*pending = p
		}
		out["deferred"] = true
		return out, true, nil
	}
	if action == "sync_node_config" {
		e.applyConfigLocked(entries, revision, false)
	} else {
		out["restart_needed"] = e.applySettingsLocked(values, revision)
	}
	e.refreshKeysLocked()
	e.changedLocked()
	out["applied"] = true
	out["revision"] = revision
	return out, true, nil
}

func (e *laneEngine) applyPendingNodeStateLocked() {
	if e.calibrating {
		return
	}
	cfg, opts := e.pendingNodeConfig, e.pendingNodeSettings
	e.pendingNodeConfig = nil
	e.pendingNodeSettings = nil
	dirty := false
	if rev, err := syncRevision(cfg); err == nil && rev > e.configRevision {
		if rows, err := nodeEntries(cfg["entries"]); err == nil {
			e.applyConfigLocked(rows, rev, false)
			dirty = true
		}
	}
	if rev, err := syncRevision(opts); err == nil && rev > e.settingsRevision {
		if values, ok := opts["settings"].(map[string]any); ok {
			e.applySettingsLocked(values, rev)
			dirty = true
		}
	}
	if dirty {
		e.refreshKeysLocked()
		e.changedLocked()
	}
}

// Capture profile snapshots under the engine's lock. A new measurement reports
// the key it was measured under until the core has linked it to a snapshot.
func (e *laneEngine) runtimeProfilesLocked() map[string]any {
	result := map[string]any{}
	for name, p := range e.profiles {
		row := make(map[string]any, len(p)+2)
		for k, v := range p {
			row[k] = v
		}
		// First observations must participate in the revision-checked echo
		// even when there were no stored profiles at bootstrap.
		if row["sync_revision"] == nil {
			row["sync_revision"] = 0
		}
		if key, ok := p["calibration_key"].(map[string]any); ok {
			row["calibration_key_hash"] = digest(key)
		} else if k, ok := e.central.keys[name]; ok {
			row["calibration_key_hash"] = k.Hash
		}
		if row["config_fingerprint"] == nil {
			if k, ok := e.central.keys[name]; ok {
				row["config_fingerprint"] = k.Fingerprint
			}
		}
		result[name] = row
	}
	return result
}
