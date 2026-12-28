package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
)

// PlatformStore keeps the platform a worker node reported last.
type PlatformStore interface {
	SetPlatform(context.Context, int64, string) error
}

// SetPlatform stores the platform of a worker node, cuda or metal. It leaves the row alone when the value is current.
func (p Postgres) SetPlatform(ctx context.Context, id int64, platform string) error {
	_, err := p.DB.ExecContext(ctx, "UPDATE providers SET node_platform=$2 WHERE id=$1 AND provider_type='logosnode' AND node_platform IS DISTINCT FROM $2", id, platform)
	return err
}

// platformOf maps the device mode in a worker status to a platform. A status
// without a usable mode (derived or none) gives "", and the stored value stays.
func platformOf(rt map[string]json.RawMessage) string {
	var devices struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal(rt["devices"], &devices) != nil {
		return ""
	}
	switch devices.Mode {
	case "nvidia":
		return "cuda"
	case "metal":
		return "metal"
	}
	return ""
}

// persistPlatform writes the platform of the session when it differs from the last value that this session wrote.
func (r *Registry) persistPlatform(s *session) {
	if r.Platforms == nil {
		return
	}
	r.mu.Lock()
	if r.sessions[s.Provider] != s {
		r.mu.Unlock()
		return
	}
	platform := platformOf(s.Runtime)
	if platform == "" || platform == s.platform {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	if err := r.Platforms.SetPlatform(s.life, s.Provider, platform); err != nil {
		if s.life.Err() == nil {
			log.Printf("store platform of provider %d: %v", s.Provider, err)
		}
		return
	}
	r.mu.Lock()
	s.platform = platform
	r.mu.Unlock()
}

// platformFor is the platform of a node: the live report if there is one, else the stored value. Empty if neither is known.
func platformFor(rt map[string]json.RawMessage, stored string) any {
	if live := platformOf(rt); live != "" {
		return live
	}
	if stored != "" {
		return stored
	}
	return nil
}

// Platform is the platform stored for a provider, empty if no worker reported one.
func (p Postgres) Platform(ctx context.Context, id int64) (string, error) {
	var platform string
	err := p.DB.QueryRowContext(ctx, `SELECT coalesce(node_platform,'') FROM providers WHERE id=$1`, id).Scan(&platform)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return platform, err
}
