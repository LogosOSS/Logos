package inferencejobs

import (
	"context"
	"crypto/rand"
	"database/sql"
	"github.com/lib/pq"
	"maps"
	"slices"
	"sync"

	"logos.local/orchestrator/protocols"
)

// Upload bytes are transient on the accepting replica. The durable job row
// stores only form fields and file metadata, including when full logging is on.
type uploads struct {
	mu        sync.Mutex
	items     map[string]*protocols.Upload
	submitted map[string]int64
}

func (s *uploads) hold(u *protocols.Upload, limit int) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.items) >= limit {
		return "", false
	}
	if s.items == nil {
		s.items = map[string]*protocols.Upload{}
	}
	id := rand.Text()
	s.items[id] = u
	return id, true
}
func (s *uploads) take(id string) *protocols.Upload {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.items[id]
	delete(s.items, id)
	delete(s.submitted, id)
	return u
}

// bind runs after INSERT commits. A claim can finish before the HTTP handler returns.
func (s *uploads) bind(token string, job int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.items[token] == nil {
		return
	}
	if s.submitted == nil {
		s.submitted = map[string]int64{}
	}
	s.submitted[token] = job
}

// An external cancellation or deletion must also release the in-memory file.
func (s *uploads) prune(ctx context.Context, db *sql.DB) error {
	s.mu.Lock()
	pending := maps.Clone(s.submitted)
	s.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT request_payload->>'upload_id' FROM jobs
 WHERE id=ANY($1::bigint[]) AND status IN ('pending','running')`, pq.Array(slices.Collect(maps.Values(pending))))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var token sql.NullString
		if err := rows.Scan(&token); err != nil {
			return err
		}
		delete(pending, token.String)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for token := range pending {
		s.take(token)
	}
	return nil
}
