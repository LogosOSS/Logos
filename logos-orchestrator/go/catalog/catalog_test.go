package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type directory struct{ role string }

func (d directory) Lookup(_ context.Context, key string) (identity.Caller, error) {
	if key != "client" {
		return identity.Caller{}, sql.ErrNoRows
	}
	return identity.Caller{ID: 3, Role: d.role}, nil
}
func (d directory) Agent(context.Context, int) (identity.Caller, error) {
	return identity.Caller{}, sql.ErrNoRows
}
func (d directory) Models(_ context.Context, id int) ([]Model, error) {
	if id != 3 {
		return nil, sql.ErrNoRows
	}
	return []Model{{"org/foo", "Example", true, []string{"logical", "shared"}}, {"bar", "", false, []string{"SHARED"}}}, nil
}
func (d directory) Names(ctx context.Context) ([]Model, error) {
	m, _ := d.Models(ctx, 3)
	return append(m, Model{Name: "claude-org/foo"}), nil
}
func TestCatalogRespectsRoleAliasCollisionsAndCursors(t *testing.T) {
	db := directory{"app_admin"}
	c := Catalog{Store: db, Auth: &identity.Public{Store: db}, Start: time.Unix(100, 0).UTC(), Stats: func(context.Context) map[string]worker.ContextWindow {
		return map[string]worker.ContextWindow{"org/foo": {Min: 200, Max: 400, Overall: 800}}
	}}
	mux := http.NewServeMux()
	c.Routes(mux)
	call := func(url string, anthropic bool, code int) map[string]any {
		t.Helper()
		req := httptest.NewRequest("GET", url, nil)
		req.Header.Set("Logos-Key", "client")
		if anthropic {
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if w.Code != code {
			t.Fatalf("%s status %d, want %d", url, w.Code, code)
		}
		var result map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	listing := call("/v1/models", false, 200)
	var ids []string
	for _, m := range listing["data"].([]any) {
		entry := m.(map[string]any)
		id := entry["id"].(string)
		if (entry["logos_default"] == true) != (id == "org/foo") {
			t.Fatal(entry)
		}
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []string{"org/foo", "logical", "bar"}) {
		t.Fatal(ids)
	}
	if call("/openai/models/planner-org_foo-2", false, 200)["max_model_len"] != float64(200) {
		t.Fatal("missing live window")
	}
	call("/v1/models/sHaReD", false, 404)
	page := call("/v1/models?limit=1", true, 200)
	if page["first_id"] != "org/foo" || page["has_more"] != true {
		t.Fatal(page)
	}
	next := call("/v1/models?after_id=org/foo", true, 200)
	if next["first_id"] != "claude-bar" || next["has_more"] != false {
		t.Fatal(next)
	}
	c.Auth.Store = directory{"app_developer"}
	if got := call("/v1/models?limit=1", true, 200)["first_id"]; got != "claude-org/foo" {
		t.Fatal(got)
	}
}

func TestWarmupIsAuthorizedAndUsesCanonicalName(t *testing.T) {
	db := directory{"app_developer"}
	accepted := 0
	c := Catalog{Store: db, Auth: &identity.Public{Store: db}, Stats: func(context.Context) map[string]worker.ContextWindow {
		return map[string]worker.ContextWindow{"org/foo": {Min: 200}}
	}, Warmup: func(_ context.Context, key int, name string) (bool, error) {
		accepted++
		if key != 3 || name != "org/foo" {
			t.Fatal(key, name)
		}
		return true, nil
	}}
	mux := http.NewServeMux()
	c.Routes(mux)
	for _, tc := range []struct {
		path, key string
		want      int
	}{
		{"/v1/models/org/foo/warmup", "invalid", 401},
		{"/v1/models/private/warmup", "client", 404},
		{"/openai/models/logical/warmup", "client", 202},
	} {
		r := httptest.NewRequest("POST", tc.path, nil)
		r.Header.Set("Logos-Key", tc.key)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Fatal(tc.path, w.Code, w.Body.String())
		}
		if w.Code == 202 {
			var v map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || v["model"] != "org/foo" || v["hint_accepted"] != true || v["status"] != "serving" || v["max_model_len"] != 200.0 {
				t.Fatal(v, err)
			}
		}
	}
	if accepted != 1 {
		t.Fatal(accepted)
	}
}
