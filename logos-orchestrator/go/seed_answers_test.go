package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"logos.local/gateway/answerreuse"
)

func TestSeedAnswersRejectsInvalidInputBeforeConnecting(t *testing.T) {
	t.Setenv("LOGOS_DB_URL", "postgresql://unused.invalid/unused")
	for _, tc := range []struct {
		args           []string
		input, message string
	}{
		{[]string{"--team-id", "1", "--key-id", "2"}, "", "exactly one"},
		{[]string{"--team-id", "0", "--key-id", "2"}, "", "exactly one"},
		{[]string{"--team-id", "1", "--context", "  "}, "", "blank"},
		{[]string{"-", "--team-id", "1", "--context", "shop"}, "invalid", "line 1"},
		{[]string{"--team-id=1", "--context=--key-id=2", "--file=--team-id=11"}, "", "--team-id=11"},
		{[]string{"--key-id=1", "--context=shop", "--file=one", "--file=two"}, "", "at most one"},
		{[]string{"--key-id=1", "--context=shop", "--file=-"}, "bad", "line 1"},
		{[]string{"--team-id=1", "--context=shop", "--file=one", "another"}, "", "at most one"},
		{[]string{"first", "--team-id=1", "--context=shop", "--", "-second"}, "", "at most one"},
		{[]string{"--team-id=1", "--context=shop", "--", "--missing-file"}, "", "--missing-file"},
		{[]string{"--key-id", "1", "--context", "a\x01b"}, "", "control characters"},
		{[]string{"--team-id", "1", "--context", "shop"}, "\n{\"question\":\"{{id}}\",\"intent\":\"track\",\"answer\":\"ok\"}", "line 2"},
	} {
		err := seedAnswers(t.Context(), tc.args, strings.NewReader(tc.input), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("error %v, want %q", err, tc.message)
		}
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "answers.jsonl")
	if err := os.WriteFile(outside, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	if err := os.Symlink(outside, "outside"); err != nil {
		t.Fatal(err)
	}
	if f, err := openSeedFile("outside"); err == nil {
		f.Close()
		t.Fatal("accepted a path outside the seed directory")
	}
}

func TestSeedAnswersUsesLiveEncoderAndScopedStorage(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_CONTRACT_DSN")
	if dsn == "" {
		t.Skip("requires migrated contract database and release encoder")
	}
	t.Setenv("LOGOS_DB_URL", dsn)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var database string
	if err := db.QueryRow("SELECT current_database()").Scan(&database); err != nil || database != "logos_orchestrator_contract_test" {
		t.Fatal("requires isolated contract database", err)
	}
	ctx := t.Context()
	name := fmt.Sprintf("seed-fixture-%d", time.Now().UnixNano())
	scope := "team:501:" + name
	defer db.Exec("DELETE FROM answer_cache WHERE context_id=$1", scope)
	var key int
	if err := db.QueryRow("INSERT INTO api_keys(key_value,name,key_type,user_id,is_active) VALUES($1,'Seed fixture','developer',501,true) RETURNING id", name).Scan(&key); err != nil {
		t.Fatal(err)
	}
	defer db.Exec("DELETE FROM api_keys WHERE id=$1", key)
	keyScope := fmt.Sprintf("key:%d:%s", key, name)
	defer db.Exec("DELETE FROM answer_cache WHERE context_id=$1", keyScope)
	dataset := `{"question":"Where is my café order {{id}}?", "intent":" status ", "answer":"On the way."}
{"question":"Where is my café order {{number}}?", "intent":"status", "answer":"ignored duplicate"}
{"question":"Where is my delivery?", "intent":"status", "answer":"On the way."}
{"question":"When does my order arrive?", "intent":"status", "answer":"On the way."}`
	t.Chdir(t.TempDir())
	if err := os.WriteFile("answers.jsonl", []byte(dataset), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	run := func(owner, id, file, input string) error {
		out.Reset()
		return seedAnswers(ctx, []string{owner, id, "--context", name, file}, strings.NewReader(input), &out, io.Discard)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--team-id", "501", "answers.jsonl", "--context", name}, "stored 3, already present 1"},
		{[]string{"answers.jsonl", "--team-id", "501", "--context", name}, "stored 0, already present 4"},
	} {
		out.Reset()
		if err := seedAnswers(ctx, tc.args, strings.NewReader(""), &out, io.Discard); err != nil || !strings.Contains(out.String(), tc.want) {
			t.Fatalf("import %v: %s (%v)", tc.args, out.String(), err)
		}
	}
	encoder, err := openEncoder()
	if err != nil {
		t.Fatal(err)
	}
	defer encoder.Close()
	for _, wording := range []string{"Where is my café order ?", "Where is my café order?"} {
		got, err := answerreuse.Lookup(ctx, db, encoder.Encode, scope, wording)
		if err != nil || !got.Accepted() || got.Intent != "status" || got.Text != "On the way." {
			t.Fatalf("lookup %q: %#v %v", wording, got, err)
		}
	}
	if err := run("--key-id", "501", "-", dataset); err == nil || !strings.Contains(err.Error(), "belongs to team 501") {
		t.Fatal(err)
	}
	if err := run("--key-id", fmt.Sprint(key), "-", dataset); err != nil || !strings.Contains(out.String(), keyScope+": stored 3") {
		t.Fatal(out.String(), err)
	}
	if _, err := db.Exec("UPDATE api_keys SET is_active=false WHERE id=$1", key); err != nil {
		t.Fatal(err)
	}
	if err := run("--key-id", fmt.Sprint(key), "-", dataset); err == nil || !strings.Contains(err.Error(), "no active API key") {
		t.Fatal(err)
	}
}

func TestSeedCompatibilityRequestNeverReparsesUserDataAsFlags(t *testing.T) {
	for request, want := range map[string]string{
		`{`:                                   "invalid seed request",
		`{"team_id":"12","file":"-"}`:         "invalid seed request",
		`{"team_id":1,"key_id":0,"file":"-"}`: "exactly one",
		`{"team_id":-2,"file":"-"}`:           "exactly one",
		`{"team_id":12,"context":"name"}`:     "empty seed file",
		`{"team_id":12,"context":"--key-id=10","file":"--team-id=11"}`: "--team-id=11",
		`{"key_id":3,"context":"name","file":"-"}`:                     "line 1",
	} {
		t.Setenv("LOGOS_SEED_REQUEST", request)
		if err := seedAnswers(t.Context(), []string{"--compat"}, strings.NewReader("invalid"), io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q got %v", want, err)
		}
	}
	if _, err := parseSeedOptions([]string{"--compat", "--team-id=2"}, io.Discard); err == nil {
		t.Fatal("mixed CLI and compatibility inputs accepted")
	}
}
