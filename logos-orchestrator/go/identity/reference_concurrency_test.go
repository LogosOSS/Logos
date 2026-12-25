package identity

import (
	"context"
	"errors"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/synctest"
)

type pausedKeys struct {
	currentKeys
	resume chan struct{}
	fault  error
}

func (s *pausedKeys) Lookup(ctx context.Context, key string) (Caller, error) {
	if s.fault != nil {
		return Caller{}, s.fault
	}
	caller, err := s.currentKeys.Lookup(ctx, key)
	if s.reads == 1 {
		<-s.resume
	}
	return caller, err
}

func TestDelayedLookupCannotRestoreRevokedIdentity(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		old := Caller{ID: 1, Role: "logos_admin", TeamPriority: 9}
		limit := int64(2)
		fresh := Caller{ID: 2, Role: "app_developer", TeamPriority: 1, LocalRPM: &limit}
		store := &pausedKeys{resume: make(chan struct{})}
		store.rows = map[string]Caller{"rotated": old}
		auth := &Public{Store: store}
		lookup := func() (Caller, bool, int) {
			req := httptest.NewRequestWithContext(t.Context(), "GET", "/v1/models", nil)
			req.Header.Set("Logos-Key", "rotated")
			w := httptest.NewRecorder()
			c, ok := auth.Authenticate(w, req)
			return c, ok, w.Code
		}
		check := func(want Caller, status int) {
			t.Helper()
			c, ok, code := lookup()
			if code != status || ok != (status == 200) || !reflect.DeepEqual(c, want) {
				t.Errorf("status=%d ok=%t id=%d role=%q priority=%d", code, ok, c.ID, c.Role, c.TeamPriority)
			}
		}

		// Hold the old snapshot while its key is revoked and then reassigned.
		done := make(chan struct{})
		go func() { defer close(done); lookup() }()
		synctest.Wait()
		delete(store.rows, "rotated")
		check(Caller{}, 401)
		store.rows["rotated"] = fresh
		check(fresh, 200)
		close(store.resume)
		<-done
		check(fresh, 200)

		// An unavailable store cannot authorize from a previous successful read.
		store.fault = errors.New("unavailable")
		check(Caller{}, 503)
		store.fault = nil
		check(fresh, 200)
	})
}
