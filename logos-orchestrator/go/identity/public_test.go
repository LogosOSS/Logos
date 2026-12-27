package identity

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"logos.local/gateway/credentials"
)

type activeKeys struct {
	agent int
	err   error
}

func (s *activeKeys) Lookup(_ context.Context, key string) (Caller, error) {
	if s.err != nil {
		return Caller{}, s.err
	}
	if key != "valid" {
		return Caller{}, sql.ErrNoRows
	}
	return Caller{ID: 5, Role: "app_developer"}, nil
}
func (s *activeKeys) Agent(_ context.Context, id int) (Caller, error) {
	if id != s.agent {
		return Caller{}, sql.ErrNoRows
	}
	return Caller{ID: id}, nil
}

func TestPublicAuthLimitsOnlyCompletedFailuresAndChecksScopedTokens(t *testing.T) {
	store := activeKeys{agent: 9}
	now := time.Now()
	token, _ := credentials.IssueAgent(9, "secret", now)
	expired, _ := credentials.IssueAgent(9, "secret", now.Add(-time.Hour))
	batch, _ := credentials.IssueBatch(9, "secret", now, time.Minute)
	failures := 0
	auth := Public{Store: &store, Secret: "secret", AllowFailure: func(*http.Request) bool { failures++; return failures <= 2 }}
	call := func(headers http.Header, want int) Caller {
		t.Helper()
		r := httptest.NewRequest("GET", "/v1/models", nil)
		for k, vals := range headers {
			for _, v := range vals {
				r.Header.Add(k, v)
			}
		}
		w := httptest.NewRecorder()
		c, ok := auth.Authenticate(w, r)
		if w.Code != want || ok != (want == 200) {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
		if want == 429 && w.Header().Get("Retry-After") != "60" {
			t.Fatal("missing retry window")
		}
		return c
	}
	call(nil, 401)
	call(http.Header{"Authorization": {batch}}, 401)
	call(http.Header{"Authorization": {expired}}, 429)
	if c := call(http.Header{"Logos_Key": {"valid"}, "Authorization": {"wrong"}}, 200); c.ID != 5 {
		t.Fatal(c)
	}
	if c := call(http.Header{"Authorization": {"bEaReR " + token}}, 200); c.ID != 9 {
		t.Fatal(c)
	}
	store.agent = 10
	call(http.Header{"Authorization": {token}}, 429)
	store.err = errors.New("database unavailable")
	call(http.Header{"Logos-Key": {"valid"}}, 503)
	if failures != 4 {
		t.Fatalf("meter recorded %d failures", failures)
	}
}
