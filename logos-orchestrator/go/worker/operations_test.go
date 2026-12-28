package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type operatorFixture struct {
	Postgres
	rev      int64
	settings map[string]json.RawMessage
}

func (s *operatorFixture) Config(_ context.Context, id int64) (NodeConfig, error) {
	if id != 7 {
		return NodeConfig{}, sql.ErrNoRows
	}
	return NodeConfig{Revision: 2, Entries: json.RawMessage(`[]`)}, nil
}
func (s *operatorFixture) Settings(context.Context, int64) (NodeSettings, error) {
	return NodeSettings{Settings: s.settings, Revision: s.rev}, nil
}
func (*operatorFixture) PrepareConfig(_ context.Context, _ int64, stored NodeConfig, entries []ConfigEntry) (ConfigPlan, []string, error) {
	plan, problems, err := newConfigPlan(stored, entries)
	plan.Entries = entries
	return plan, problems, err
}
func (s *operatorFixture) SaveConfig(context.Context, int64, int64, *int64, ConfigPlan) (int64, bool, ConfigEffects, error) {
	return 3, true, ConfigEffects{}, nil
}
func (s *operatorFixture) Platform(context.Context, int64) (string, error) { return "", nil }
func (s *operatorFixture) ReplaceSettings(_ context.Context, id, expected int64, u *int64, v map[string]json.RawMessage) (int64, bool, error) {
	if expected != s.rev {
		return s.rev, false, nil
	}
	s.rev++
	s.settings = v
	return s.rev, true, nil
}
func TestOperatorConfigRevisionAndLegacyImport(t *testing.T) {
	m := http.NewServeMux()
	o := Operations{Registry: NewRegistry(time.Minute), Store: &operatorFixture{settings: map[string]json.RawMessage{"gpu_devices": json.RawMessage(`"old-format"`)}}, Secret: "ops"}
	o.Routes(m)
	cases := []struct {
		path, body, secret string
		code               int
		field              string
	}{{"node_settings/get", `{"provider_id":7}`, "", 401, "internal secret"}, {"node_config/get", `{"provider_id":3}`, "ops", 404, "Provider 3"}, {"node_config/get", `{"provider_id":7}`, "ops", 200, "revision"}, {"node_config/replace", `{"provider_id":7,"entries":[],"expected_revision":0}`, "ops", 200, "config_revision"}, {"node_config/replace", `{"provider_id":7,"entries":[{"model_name":"a","overrides":{"gpu_devices":"0"}}],"expected_revision":0}`, "ops", 400, "belongs in capability"}, {"node_config/replace", `{"provider_id":7,"entries":[{"model_name":"a"}],"expected_revision":0}`, "ops", 503, "Worker not connected"}, {"node_settings/replace", `{"provider_id":7,"settings":{"gpu_devices":"old-format","gpu_poll_interval":20},"expected_revision":0}`, "ops", 200, "\"applied\":false"}, {"node_settings/replace", `{"provider_id":7,"settings":{},"expected_revision":0}`, "ops", 409, "revision 1"}, {"node_settings/replace", `{"provider_id":7,"settings":{"gpu_devices":"-1","gpu_poll_interval":0},"expected_revision":1}`, "ops", 400, "whole seconds"}}
	for _, c := range cases {
		w := httptest.NewRecorder()
		q := httptest.NewRequest("POST", "/internal/logosnode/"+c.path, strings.NewReader(c.body))
		q.Header.Set("Authorization", "Bearer "+c.secret)
		m.ServeHTTP(w, q)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.field) {
			t.Errorf("%s: %d %s", c.path, w.Code, w.Body.String())
		}
	}
}
func operatorDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires PostgreSQL fixture")
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	var current string
	if e = db.QueryRowContext(ctx, "SELECT current_database()").Scan(&current); e != nil || current != "logos_orchestrator_test" && !strings.HasPrefix(current, "logos_ops_check_") {
		t.Fatalf("use a disposable operator database: %s %v", current, e)
	}
	return db
}

func TestConcurrentOperatorReplacementUsesCompareAndSwap(t *testing.T) {
	db := operatorDB(t)
	ctx := t.Context()
	var e error
	var id int64
	if e = db.QueryRowContext(ctx, `INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id`, "operator-"+randomID()).Scan(&id); e != nil {
		t.Fatal(e)
	}
	defer db.Exec("DELETE FROM providers WHERE id=$1", id)
	store := Postgres{db}
	unknown := int64(-38473)
	wins := make(chan bool, 2)
	var wg sync.WaitGroup
	for _, model := range []string{"a", "b"} {
		wg.Go(func() {
			plan, issues, err := store.PrepareConfig(ctx, id, NodeConfig{}, []ConfigEntry{{Model: model, Capability: map[string]any{}, Overrides: map[string]any{}}})
			if err != nil || len(issues) > 0 {
				t.Errorf("prepare: %v %v", issues, err)
			}
			rev, saved, _, e := store.SaveConfig(ctx, id, 0, &unknown, plan)
			if e != nil || rev != 1 {
				t.Errorf("config: %d %v", rev, e)
			}
			wins <- saved
		})
	}
	wg.Wait()
	first, second := <-wins, <-wins
	if first == second {
		t.Fatal("expected exactly one write")
	}
	cfg, e := store.Config(ctx, id)
	if e != nil || cfg.Revision != 1 || !cfg.Imported {
		t.Fatal(cfg, e)
	}
	if rev, ok, e := store.ReplaceSettings(ctx, id, 0, nil, map[string]json.RawMessage{"gpu_devices": json.RawMessage(`"0"`)}); e != nil || rev != 1 || !ok {
		t.Fatal(rev, ok, e)
	}
	if rev, ok, e := store.ReplaceSettings(ctx, id, 0, nil, map[string]json.RawMessage{}); e != nil || rev != 1 || ok {
		t.Fatal(rev, ok, e)
	}
	// A locked lane can appear in both its own and the whole-worker record.
	// Preserve the earlier controller's scalar mark across concurrent attempts.
	if _, e = db.ExecContext(ctx, `INSERT INTO lane_locks(provider_id,lane_id,restore_lanes) VALUES ($1,'*','{"l":{"lane_config":{"model":"a"},"unloading":1}}'), ($1,'l','{"l":{"lane_config":{"model":"a"},"unloading":1}}')`, id); e != nil {
		t.Fatal(e)
	}
	for _, step := range []struct {
		stamp float64
		add   bool
	}{{2, true}, {3, true}, {2, false}, {2, false}} {
		if e = store.MarkUnload(ctx, id, "l", step.stamp, step.add); e != nil {
			t.Fatal(e)
		}
	}
	var count int
	if e = db.QueryRowContext(ctx, `SELECT count(*) FROM lane_locks WHERE provider_id=$1 AND restore_lanes->'l'->'unloading'='[1,3]'::jsonb AND restore_lanes->'l'->'lane_config'->>'model'='a'`, id).Scan(&count); e != nil || count != 2 {
		t.Fatal(count, e)
	}

	// Only the confirmed absence clears an accepted unload. A new lane
	// observed while the whole-worker lock remains held gets its own snapshot.
	live := coldLane{laneTelemetry: laneTelemetry{ID: "fresh", Model: "fresh-model", State: "loaded"}, Config: map[string]any{"model": "fresh-model", "gpu_devices": "0"}}
	if job, _, e := store.captureLocked(ctx, id, []coldLane{live}, nil); e != nil || job != nil {
		t.Fatal(job, e)
	}
	job, snapshot, e := store.captureLocked(ctx, id, nil, nil)
	if e != nil || job == nil || job.id != "fresh" || !snapshot.revisions["*"].held || !snapshot.revisions["l"].held {
		t.Fatal(job, e)
	}
	if ok, e := store.restoreStillHeld(ctx, id, job); e != nil || !ok {
		t.Fatal(ok, e)
	}
	if _, e := db.ExecContext(ctx, "UPDATE lane_locks SET revision=revision+1 WHERE provider_id=$1", id); e != nil {
		t.Fatal(e)
	}
	if ok, e := store.restoreStillHeld(ctx, id, job); e != nil || ok {
		t.Fatal(ok, e)
	}
	if _, e := db.ExecContext(ctx, "UPDATE lane_locks SET locked=false,revision=revision+1 WHERE provider_id=$1", id); e != nil {
		t.Fatal(e)
	}
	after, unlocked, e := store.captureLocked(ctx, id, nil, nil)
	if e != nil || after != nil || len(unlocked.revisions) != 2 || unlocked.revisions["*"].held || unlocked.revisions["l"].held || unlocked.revisions["*"].revision <= snapshot.revisions["*"].revision {
		t.Fatal(after, unlocked, e)
	}
}
