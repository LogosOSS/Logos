package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/profiles"
)

type rootFixture struct {
	laneOpsFixture
	recorded *int64
}

func (*rootFixture) AdminUser(_ context.Context, key string) (*int64, error) {
	if key != "root" {
		return nil, nil
	}
	n := int64(24)
	return &n, nil
}
func (f *rootFixture) SaveConfig(_ context.Context, _ int64, _ int64, user *int64, _ ConfigPlan) (int64, bool, ConfigEffects, error) {
	f.recorded = user
	return 7, true, ConfigEffects{}, nil
}
func (*rootFixture) InvalidateProfile(_ context.Context, id int64, reason string) ([]profiles.Affected, error) {
	if id != 4 || reason != "invalidated by admin" {
		return nil, sql.ErrNoRows
	}
	return []profiles.Affected{{Provider: 7, Model: "demo"}, {Provider: 7, Model: "other"}}, nil
}

func (*rootFixture) ClearUnsupportedRevision(_ context.Context, id int64, name string) (*int64, error) {
	if id != 7 || name != "m" {
		return nil, sql.ErrNoRows
	}
	n := int64(9)
	return &n, nil
}

func TestNodeRootKeyBoundaryAndRecordedAuthor(t *testing.T) {
	mux := http.NewServeMux()
	f := &rootFixture{}
	o := Operations{Registry: NewRegistry(time.Minute), Store: f, Secret: "internal"}
	o.Routes(mux)
	call := func(path, key string) *httptest.ResponseRecorder {
		q := httptest.NewRequest("POST", nodePath+path, strings.NewReader(`{"logos_key":"`+key+`","provider_id":7,"model_name":"m","calibration_id":4,"lane_id":"l","expected_revision":0,"user_id":99,"entries":[]}`))
		q.Header.Set("Authorization", "Bearer internal")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, q)
		return w
	}
	for _, path := range []string{"calibrate_uncalibrated", "stop_calibration", "calibration-sharing", "model-profiles/reset", "model-profiles/clear-unsupported", "model-calibrations/invalidate", "node-config/replace", "lanes/delete"} {
		if w := call(path, "ordinary"); w.Code != 403 {
			t.Fatalf("%s: %d", path, w.Code)
		}
	}
	for path, want := range map[string]string{"model-calibrations/invalidate": `"model_name":"other"`, "model-profiles/clear-unsupported": `"sync_revision":9`} {
		if w := call(path, "root"); w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatal(path, w.Code, w.Body)
		}
	}
	for _, action := range []string{"stop_calibration", "calibrate_uncalibrated", "lanes/delete"} {
		if w := call(action, "root"); w.Code != 503 || !strings.Contains(w.Body.String(), "Worker not connected") {
			t.Fatal(action, w.Code, w.Body)
		}
	}
	if w := call("node-config/replace", "root"); w.Code != 200 || f.recorded == nil || *f.recorded != 24 {
		t.Fatal(w.Code, w.Body.String(), f.recorded)
	}
	if w := call("calibration-sharing", "root"); w.Code != 200 || !strings.Contains(w.Body.String(), "shared_profiles") {
		t.Fatal(w.Code, w.Body.String())
	}
}
func TestProfileResetAndInvalidationKeepTheContextHighWater(t *testing.T) {
	ds := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if ds == "" {
		t.Skip("requires Liquibase database")
	}
	db, err := sql.Open("postgres", ds)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	var name string
	if err = db.QueryRowContext(ctx, "SELECT current_database()").Scan(&name); err != nil || name != "logos_orchestrator_test" && !strings.HasPrefix(name, "logos_ops_check_") {
		t.Fatal(name, err)
	}
	var provider, id int64
	if err = db.QueryRowContext(ctx, "INSERT INTO providers(name,provider_type,base_url,auth_name,auth_format) VALUES('fixture-admin-profiles','logosnode','','','{}') RETURNING id").Scan(&provider); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM providers WHERE id=$1", provider)
	if err = db.QueryRowContext(ctx, `INSERT INTO model_calibrations(model_name,calibration_key_hash,profile,source_provider_id,calibrated_at) VALUES('a','fixture','{}',$1,now()) RETURNING id`, provider).Scan(&id); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM model_calibrations WHERE id=$1", id)
	q := `INSERT INTO model_profiles(provider_id,model_name,profile,calibration_id,base_residency_mb,disk_size_bytes,max_reported_context_length,sync_revision)
        VALUES($1,$2,'{"calibration_unsupported":true,"calibration_unsupported_reason":"old","base_residency_mb":120,"disk_size_bytes":99}',$3,120,99,8192,0)`
	for _, model := range []string{"a", "b"} {
		if _, err = db.ExecContext(ctx, q, provider, model, id); err != nil {
			t.Fatal(err)
		}
	}
	store := Postgres{DB: db}
	if rev, err := store.ClearUnsupportedRevision(ctx, provider, "a"); err != nil || rev == nil || *rev != 1 {
		t.Fatal(rev, err)
	}
	if rev, err := store.ClearUnsupportedRevision(ctx, provider, "a"); err != nil || rev != nil {
		t.Fatal(rev, err)
	}
	if rows, err := store.ResetProfiles(ctx, provider, []string{}); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if rows, err := store.ResetProfiles(ctx, provider, []string{"a"}); err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	if rows, err := store.InvalidateProfile(ctx, id, "fixture"); err != nil || len(rows) != 1 || rows[0].Model != "b" {
		t.Fatal(rows, err)
	}
	if rows, err := store.InvalidateProfile(ctx, id, "again"); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	for _, model := range []string{"a", "b"} {
		var high, revision int
		var link, disk *int64
		var raw []byte
		if err = db.QueryRowContext(ctx, "SELECT max_reported_context_length,sync_revision,calibration_id,disk_size_bytes,profile FROM model_profiles WHERE provider_id=$1 AND model_name=$2", provider, model).Scan(&high, &revision, &link, &disk, &raw); err != nil {
			t.Fatal(err)
		}
		profile := map[string]any{}
		if e := json.Unmarshal(raw, &profile); e != nil {
			t.Fatal(e)
		}
		if high != 8192 || link != nil || profile["base_residency_mb"] != nil || model == "a" && (len(profile) != 0 || disk != nil || revision != 2) || model == "b" && (disk == nil || *disk != 99 || revision != 1) {
			t.Fatal(model, high, revision, link, disk, profile)
		}
	}
}
