package main

import (
	"testing"

	"logos.local/orchestrator/internal/testdb"
)

func TestSeedOwnerRequiresExistingTeam(t *testing.T) {
	db, _ := testdb.Open(t)
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("CREATE TABLE teams(id integer primary key); INSERT INTO teams VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	if err := verifySeedOwner(t.Context(), tx, 1, 0); err != nil {
		t.Fatal(err)
	}
	if err := verifySeedOwner(t.Context(), tx, 99, 0); err == nil || err.Error() != "there is no team 99" {
		t.Fatal("missing seed owner", err)
	}
}
