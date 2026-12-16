package main

import (
	"context"
	"strings"
)

type volumeCleanup struct {
	ID         int64  `json:"id"`
	VolumeName string `json:"volume_name"`
	CacheName  string `json:"cache_name"`
}

func removedVolumeRoute(path string) (string, bool) {
	path, haveVolumes := strings.CutPrefix(path, "volumes/")
	key, removed := strings.CutSuffix(path, "/removed")
	return key, haveVolumes && removed && key != "" && !strings.Contains(key, "/")
}

func (d database) pendingVolumes(ctx context.Context) ([]volumeCleanup, error) {
	rows, err := d.QueryContext(ctx, "SELECT id, volume_name, cache_name FROM agent_worker_cleanup ORDER BY id LIMIT 10")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cleanup := make([]volumeCleanup, 0, 10)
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
