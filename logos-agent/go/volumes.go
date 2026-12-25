package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

type volumeCleanup struct {
	ID         int64  `json:"id"`
	VolumeName string `json:"volume_name"`
	CacheName  string `json:"cache_name"`
}

// The integer path parameter also accepts an all-zero fractional part.
func cleanupID(key string) (int64, bool) {
	whole, fraction, point := strings.Cut(strings.TrimSpace(key), ".")
	if point && (fraction == "" || strings.Trim(fraction, "0") != "") {
		return 0, false
	}
	return parseDecimalID(whole)
}

func removedVolumeRoute(path string) (string, bool) {
	path, haveVolumes := strings.CutPrefix(path, "volumes/")
	key, removed := strings.CutSuffix(path, "/removed")
	return key, haveVolumes && removed && key != "" && !strings.Contains(key, "/")
}

func (a *agentAPI) pendingVolumes(w http.ResponseWriter, r *http.Request) {
	var after int64
	if r.ContentLength != 0 {
		var page map[string]*int64
		dec := json.NewDecoder(r.Body)
		if dec.Decode(&page) != nil || page == nil || dec.Decode(new(any)) != io.EOF {
			reject(w, 422, "Invalid volume cursor")
			return
		}
		if n, set := page["after"]; set {
			if n == nil || *n < 0 {
				reject(w, 422, "Invalid volume cursor")
				return
			}
			after = *n
		}
	}
	rows, err := a.store.pendingVolumes(r.Context(), after)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	respond(w, 200, rows)
}

func (d database) pendingVolumes(ctx context.Context, after int64) ([]volumeCleanup, error) {
	rows, err := d.QueryContext(ctx, "SELECT id, volume_name, cache_name FROM agent_worker_cleanup WHERE id > $1 ORDER BY id LIMIT 100", after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cleanup := make([]volumeCleanup, 0)
	for rows.Next() {
		var row volumeCleanup
		if err := rows.Scan(&row.ID, &row.VolumeName, &row.CacheName); err != nil {
			return nil, err
		}
		cleanup = append(cleanup, row)
	}
	return cleanup, rows.Err()
}

func (d database) removeVolume(ctx context.Context, id int64) error {
	_, err := d.ExecContext(ctx, "DELETE FROM agent_worker_cleanup WHERE id=$1", id)
	return err
}
