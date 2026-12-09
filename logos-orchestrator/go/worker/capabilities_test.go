package worker

import (
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestAnnouncedCatalogInPostgres(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires a migrated orchestrator test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_test" {
		t.Fatalf("expected isolated logos_orchestrator_test, got %q: %v", database, err)
	}
	ctx := t.Context()
	p := Postgres{DB: db}
	prefix := "catalog-test-" + randomID()
	model := prefix + "/Qwen"
	stale := prefix + "/older"
	ids := make([]int64, 2)
	defer func() {
		for _, id := range ids {
			if _, err := db.Exec("DELETE FROM providers WHERE id=$1", id); err != nil {
				t.Error(err)
			}
		}
		if _, err := db.Exec("DELETE FROM models WHERE name IN ($1,$2)", model, stale); err != nil {
			t.Error(err)
		}
	}()
	for i := range ids {
		if err := db.QueryRow("INSERT INTO providers(name,auth_name,auth_format) VALUES($1,'','{}') RETURNING id", prefix).Scan(&ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	var calls sync.WaitGroup
	for _, id := range ids {
		calls.Go(func() {
			if err := p.SyncCapabilities(ctx, id, []string{model, stale, model, "invalid\nname"}); err != nil {
				t.Error(err)
			}
		})
	}
	calls.Wait()
	if t.Failed() {
		return
	}
	if err := p.SyncCapabilities(ctx, ids[0], []string{model}); err != nil {
		t.Fatal(err)
	}
	if err := p.SyncCapabilities(ctx, ids[1], nil); err != nil {
		t.Fatal(err)
	}
	if err := p.SyncCapabilities(ctx, -1, []string{model}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown provider: %v", err)
	}
	count := func(query string, want int, args ...any) {
		t.Helper()
		var n int
		if err := db.QueryRow(query, args...).Scan(&n); err != nil || n != want {
			t.Fatalf("%s => %d, want %d: %v", query, n, want, err)
		}
	}
	count("SELECT count(*) FROM models WHERE name IN ($1,$2)", 2, model, stale)
	count("SELECT count(*) FROM model_provider WHERE provider_id IN ($1,$2)", 1, ids[0], ids[1])
	count("SELECT count(*) FROM logosnode_provider_keys WHERE provider_id IN ($1,$2)", 2, ids[0], ids[1])
	count("SELECT count(*) FROM team_model_permissions g JOIN models m ON m.id=g.model_id WHERE m.name IN ($1,$2)", 0, model, stale)
	inventory, err := p.Deployments(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if !slices.ContainsFunc(inventory, func(d Deployment) bool {
			if !d.Local || d.Provider != id {
				return false
			}
			if id == ids[1] {
				return d.Model == nil
			}
			return d.Model != nil && *d.Model == model
		}) {
			t.Fatalf("missing deployment inventory for %d", id)
		}
	}
	newest := time.Now().UTC()
	older := newest.Add(-time.Hour)
	logText := "dated diagnostic"
	if err := p.WriteProbe(ctx, ids[0], model, &newest, []byte(`{"success":false,"error":"test","stages":["load"]}`), &logText); err != nil {
		t.Fatal(err)
	}
	if err := p.WriteProbe(ctx, ids[0], model, &older, []byte(`{"success":true}`), nil); err != nil {
		t.Fatal(err)
	}
	logs, err := p.ProbeLogs(ctx, model)
	if err != nil || len(logs) != 1 {
		t.Fatal(logs, err)
	}
	var entry struct {
		Success bool
		Text    string `json:"log_text"`
		Stages  []string
	}
	if err := json.Unmarshal(logs[0], &entry); err != nil || entry.Success || entry.Text != logText || !slices.Equal(entry.Stages, []string{"load"}) {
		t.Fatal(entry, err)
	}

}
