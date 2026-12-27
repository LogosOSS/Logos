// Package testdb provides isolated PostgreSQL schemas to integration tests.
package testdb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	_ "github.com/lib/pq"
)

func Open(t *testing.T) (*sql.DB, string) {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated test postgres")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	// Keep the session-local schema helper on one connection. Bind the name
	// as data and have PostgreSQL quote the identifier for both operations.
	conn, err := admin.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	var name string
	if e := conn.QueryRowContext(t.Context(), "SELECT current_database()").Scan(&name); e != nil || name != "logos_orchestrator_test" {
		t.Fatal("requires logos_orchestrator_test database", e)
	}
	schema := "orchestrator_test_" + strings.ToLower(rand.Text())[:14]
	if _, err := conn.ExecContext(t.Context(), `CREATE FUNCTION pg_temp.test_schema(schema_name text, release boolean)
 RETURNS void LANGUAGE plpgsql AS $$
 BEGIN
  IF release THEN
   EXECUTE format('DROP SCHEMA %I CASCADE',schema_name);
  ELSE
   EXECUTE format('CREATE SCHEMA %I',schema_name);
  END IF;
 END $$`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), "SELECT pg_temp.test_schema($1,false)", schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := conn.ExecContext(context.Background(), "SELECT pg_temp.test_schema($1,true)", schema); err != nil {
			t.Error(err)
		}
	})
	if strings.HasPrefix(dsn, "postgres") {
		u, e := url.Parse(dsn)
		if e != nil {
			t.Fatal(e)
		}
		q := u.Query()
		q.Set("search_path", schema)
		u.RawQuery = q.Encode()
		dsn = u.String()
	} else {
		dsn += " search_path=" + schema
	}
	db, e := sql.Open("postgres", dsn)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	return db, dsn
}
