package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

type retiredWorkspace struct {
	ID       int64  `json:"id"`
	Checkout string `json:"volume_name"`
	Cache    string `json:"cache_name"`
}

// Advance past failures during this sweep. The next sweep starts at the head again.
func (w *worker) cleanup(ctx context.Context) error {
	var after int64
	var first error
	failed := 0
	for {
		var rows []retiredWorkspace
		if err := w.core.call(ctx, "volumes/pending", record{"after": after}, &rows); err != nil {
			return err
		}
		// Older versions of Core may return the same page regardless of the cursor.
		rows = slices.DeleteFunc(rows, func(row retiredWorkspace) bool { return row.ID <= after })
		if len(rows) == 0 {
			break
		}
		for _, r := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			after = max(after, r.ID)
			if err := w.cleanupWorkspace(ctx, r); err != nil {
				first = cmp.Or(first, err)
				failed++
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("workspace cleanup deferred for %d entries (%T)", failed, first)
	}
	return nil
}

func (w *worker) cleanupWorkspace(ctx context.Context, r retiredWorkspace) error {
	if !strings.HasPrefix(r.Checkout, "logos_agent_ws_") || !strings.HasPrefix(r.Cache, "logos_agent_cache_") || strings.ContainsAny(r.Checkout+r.Cache, "/:\\") {
		return errors.New("invalid managed volume cleanup request")
	}
	for _, name := range []string{r.Checkout, r.Cache} {
		if err := w.engine.removeRetiredVolume(ctx, name); err != nil {
			return err
		}
	}
	return w.core.call(ctx, fmt.Sprintf("volumes/%d/removed", r.ID), record{}, nil)
}

func (e *engine) removeRetiredVolume(ctx context.Context, name string) error {
	remove := func() error {
		err := e.request(ctx, "DELETE", "/volumes/"+url.PathEscape(name)+"?force=false", nil, nil)
		if statusIs(err, 404) {
			return nil
		}
		return err
	}
	if err := remove(); !statusIs(err, 409) {
		return err
	}

	if err := e.removeStoppedMounts(ctx, name); err != nil {
		return err
	}
	return remove()
}

// Retired workspaces may still have stopped containers from a previous installation.
func (e *engine) removeStoppedMounts(ctx context.Context, name string) error {
	filter, _ := json.Marshal(record{"volume": []string{name}})
	q := url.Values{"all": {"true"}, "filters": {string(filter)}}
	var rows []containerRow
	if err := e.request(ctx, "GET", "/containers/json?"+q.Encode(), nil, &rows); err != nil {
		return err
	}
	for _, c := range rows {
		stopped := c.State == "created" || c.State == "exited" || c.State == "dead"
		if !stopped || c.Labels["logos.agent.managed"] != "true" || c.ID == "" {
			return errors.New("retired volume still has an active or unmanaged mount")
		}
	}
	for _, c := range rows {
		err := e.request(ctx, "DELETE", "/containers/"+url.PathEscape(c.ID)+"?force=false", nil, nil)
		if err != nil && !statusIs(err, 404) {
			return err
		}
	}
	return nil
}
