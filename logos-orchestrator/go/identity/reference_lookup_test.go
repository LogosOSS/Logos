package identity

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"testing"
)

type currentKeys struct {
	activeKeys
	rows  map[string]Caller
	reads int
}

func (s *currentKeys) Lookup(_ context.Context, key string) (Caller, error) {
	s.reads++
	if row, ok := s.rows[key]; ok {
		return row, nil
	}
	return Caller{}, sql.ErrNoRows
}

func TestPublicAuthObservesCurrentGrantsWithoutReferenceCaching(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "0")
	store := &currentKeys{rows: map[string]Caller{"first": {ID: 1, TeamPriority: 2}, "second": {ID: 2, TeamPriority: 5}}}
	auth := Public{Store: store}
	check := func(name string, id, priority int) {
		t.Helper()
		before := store.reads
		req := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/models", nil)
		req.Header.Set("Logos-Key", name)
		w := httptest.NewRecorder()
		caller, ok := auth.Authenticate(w, req)
		if store.reads != before+1 || ok != (id != 0) || caller.ID != id || caller.TeamPriority != priority || !ok && w.Code != 401 {
			t.Errorf("reads=%d status=%d caller=%d priority=%d", store.reads-before, w.Code, caller.ID, caller.TeamPriority)
		}
	}
	check("first", 1, 2)
	check("second", 2, 5)
	check("unknown", 0, 0)
	store.rows["first"] = Caller{ID: 1, TeamPriority: 9}
	check("first", 1, 9)
	delete(store.rows, "first")
	check("first", 0, 0)
	store.rows["first"] = Caller{ID: 3, TeamPriority: 1}
	check("first", 3, 1)
	check("second", 2, 5)
}
