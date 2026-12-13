package main

import (
	"database/sql"
	"os"
	"testing"
	"time"
)

func TestRequestedModelRecordsAliasRequestsOnly(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_GATEWAY_TEST_DSN for the disposable ledger integration test")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := t.Context()
	var allowed bool
	err = db.QueryRowContext(ctx, `SELECT current_database()='logos_gateway_test' AND EXISTS
  (SELECT 1 FROM api_keys WHERE id=501 AND key_value='lg-bench-gw-0000')`).Scan(&allowed)
	if err != nil || !allowed {
		t.Fatalf("expected isolated, seeded logos_gateway_test: %v", err)
	}
	alias := queueID("requested-alias")
	if _, err := db.ExecContext(ctx, "INSERT INTO model_aliases(model_id,alias) VALUES(501,$1)", alias); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DELETE FROM model_aliases WHERE alias=$1", alias) })
	a := newAdmission(db, "")
	g := Gateway{db: db, admission: a}
	for _, prepared := range []struct {
		target **sql.Stmt
		query  string
	}{{&a.keyStatement, quotaQuery}, {&g.exactDeployments, exactDeploymentQuery}, {&g.allDeployments, allDeploymentsQuery}} {
		if *prepared.target, err = db.Prepare(prepared.query); err != nil {
			t.Fatal(err)
		}
		defer (*prepared.target).Close()
	}
	k, _, err := a.auth(ctx, "lg-bench-gw-0000")
	if err != nil {
		t.Fatal(err)
	}
	read := func(id int) sql.NullString {
		t.Helper()
		t.Cleanup(func() { _, _ = db.Exec("DELETE FROM log_entry WHERE id=$1", id) })
		var requested sql.NullString
		if err := db.QueryRowContext(ctx, "SELECT requested_model FROM log_entry WHERE id=$1", id).Scan(&requested); err != nil {
			t.Fatal(err)
		}
		return requested
	}
	for _, tc := range []struct{ typed, want string }{{alias, alias}, {"BENCH-CLOUD-MODEL", ""}, {"bench-cloud-model", ""}} {
		ds, err := g.deployments(ctx, k.id, tc.typed)
		if err != nil || len(ds) == 0 || ds[0].model != 501 {
			t.Fatalf("%s resolved to %+v: %v", tc.typed, ds, err)
		}
		id, err := g.reserve(ctx, k, ds[0], time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if got := read(id); got.Valid != (tc.want != "") || got.String != tc.want {
			t.Fatalf("%s stored requested_model %+v", tc.typed, got)
		}
		if err := a.recordRejection(k, ds[0], &admissionFailure{status: 429, message: "synthetic rejection"}); err != nil {
			t.Fatal(err)
		}
		var rejectedID int
		if err := db.QueryRowContext(ctx, `SELECT id FROM log_entry WHERE api_key_id=$1
  AND error_message='HTTP 429: synthetic rejection' ORDER BY id DESC LIMIT 1`, k.id).Scan(&rejectedID); err != nil {
			t.Fatal(err)
		}
		if got := read(rejectedID); got.Valid != (tc.want != "") || got.String != tc.want {
			t.Fatalf("%s rejection stored requested_model %+v", tc.typed, got)
		}
	}
}

func TestAliasGrantFollowsTheAlias(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("requires disposable gateway database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var key, otherModel, aliasID int
	if err = tx.QueryRow(`INSERT INTO api_keys(key_value,name,key_type,team_id,user_id,environment,log,settings,is_active,use_custom_permissions)
		VALUES('alias-grant-key','alias-grant-key','application',501,501,'test','BILLING','{}',true,true) RETURNING id`).Scan(&key); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow("INSERT INTO models(name) VALUES('alias-grant-other-model') RETURNING id").Scan(&otherModel); err != nil {
		t.Fatal(err)
	}
	if err = tx.QueryRow("INSERT INTO model_aliases(model_id,alias) VALUES(501,'alias-grant-alias') RETURNING id").Scan(&aliasID); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []struct {
		q    string
		args []any
	}{
		{"INSERT INTO model_provider(provider_id,model_id) VALUES(501,$1)", []any{otherModel}},
		{"INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES($1,501)", []any{key}},
		{"INSERT INTO api_key_alias_permissions(api_key_id,alias_id) VALUES($1,$2)", []any{key, aliasID}},
	} {
		if _, err = tx.Exec(stmt.q, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	exact, err := tx.Prepare(exactDeploymentQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer exact.Close()
	all, err := tx.Prepare(allDeploymentsQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer all.Close()
	g := Gateway{exactDeployments: exact, allDeployments: all}
	reach := func(name string) int {
		t.Helper()
		ds, err := g.deployments(t.Context(), key, name)
		if err != nil {
			t.Fatal(err)
		}
		if len(ds) == 0 {
			return 0
		}
		return ds[0].model
	}
	if reach("alias-grant-alias") != 501 || reach("bench-cloud-model") != 501 || reach("alias-grant-other-model") != 0 {
		t.Fatal("an alias grant reaches only its current target, by alias and by canonical name")
	}
	if _, err = tx.Exec("UPDATE model_aliases SET model_id=$1 WHERE id=$2", otherModel, aliasID); err != nil {
		t.Fatal(err)
	}
	if reach("alias-grant-alias") != otherModel || reach("alias-grant-other-model") != otherModel || reach("bench-cloud-model") != 0 {
		t.Fatal("moving the alias moves the access")
	}
	if _, err = tx.Exec("DELETE FROM model_aliases WHERE id=$1", aliasID); err != nil {
		t.Fatal(err)
	}
	if reach("alias-grant-other-model") != 0 {
		t.Fatal("deleting the alias removes the access")
	}
}
