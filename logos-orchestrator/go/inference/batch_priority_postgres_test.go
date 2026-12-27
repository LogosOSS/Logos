package inference

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"testing"

	"logos.local/orchestrator/identity"
)

func TestLocalBatchPriorityIsBoundToTheAuthenticatedKey(t *testing.T) {
	f := newRoutingFixture(t)
	f.exec("UPDATE api_keys SET default_priority=9, key_type='application' WHERE id=$1", f.key.ID)
	const header = "X-Logos-Internal-Batch-Priority"
	const secret = "fixture"
	// The gateway signs the decimal key ID, using a hex digest on the wire.
	tag := func(id int) string {
		mac := hmac.New(sha256.New, []byte(secret))
		fmt.Fprintf(mac, "batch-low:%d", id)
		return hex.EncodeToString(mac.Sum(nil))
	}
	valid := tag(f.key.ID)
	a := API{DB: f.db, Candidates: f.candidates}
	for _, tc := range []struct {
		name, secret string
		tags         []string
		want         int
	}{
		{"batch", secret, []string{valid}, 1},
		{"interactive", secret, nil, 9},
		{"different key", secret, []string{tag(f.key.ID + 1)}, 9},
		{"no secret", "", []string{valid}, 9},
		{"mismatched secret", "other", []string{valid}, 9},
		{"duplicate", secret, []string{valid, valid}, 9},
		{"unsigned", secret, []string{"1"}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := identity.Public{Store: identity.Postgres{DB: f.db}, Secret: tc.secret}
			r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
			r.Header.Set("Authorization", "Bearer "+f.name)
			for _, tag := range tc.tags {
				r.Header.Add(header, tag)
			}
			key, ok := auth.Authenticate(httptest.NewRecorder(), r)
			if !ok {
				t.Fatal("could not authenticate fixture")
			}
			choices, bad := a.choices(t.Context(), key, r.Header, f.name, map[string]any{"model": f.name}, "")
			if bad != nil || len(choices) != 1 {
				t.Fatal("no local deployment", bad)
			}
			if p := choices[0].priority; p.Value != tc.want || p.Role != 2 {
				t.Errorf("queue priority %+v, want value %d and application role", p, tc.want)
			}
			if r.Header.Values(header) != nil {
				t.Error("batch priority was not consumed")
			}
		})
	}
}
