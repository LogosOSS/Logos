package nightly

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/lib/pq"
)

type contract struct {
	Input    []json.RawMessage
	Snapshot struct{ ID string }
	Native   json.RawMessage
	Replayed map[string]any
}

func original(t *testing.T) contract {
	t.Helper()
	b, err := os.ReadFile("testdata/workload.json")
	if err != nil {
		t.Fatal(err)
	}
	var v contract
	if err = json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSnapshotIdentityMatchesPythonAndExcludesCredentials(t *testing.T) {
	v := original(t)
	var entries []data
	for i, raw := range v.Input {
		p, op, err := input(raw, false)
		if err != nil || op != "chat/completions" {
			t.Fatal(p, op, err)
		}
		entries = append(entries, data{"source_log_id": int64(i + 1), "body": p})
	}
	id, compact, err := content(7, "synthetic", entries)
	if err != nil || id != v.Snapshot.ID || strings.Contains(compact, "private") {
		t.Fatal(id, compact, err)
	}
	native, op, err := input(v.Native, true)
	if err != nil || !reflect.DeepEqual(data{"operation": op, "body": native}, v.Replayed) {
		t.Fatal(native, op, err)
	}
	for _, raw := range []string{`{"messages":[{"role":"user","content":[{"type":"image","source":"network"}]}]}`, `{"messages":[{"role":"user","content":"question"}],"tools":[{"type":"web_search"}]}`, `{"messages":[{"role":"user","content":"question"}],"api_base":"other"}`} {
		if _, _, e := input([]byte(raw), true); e == nil {
			t.Fatal("unexpected replay", raw)
		}
	}
}

func isolatedDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated test postgres")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	if e := admin.QueryRow("SELECT current_database()").Scan(&name); e != nil || name != "logos_orchestrator_test" {
		t.Fatal("requires logos_orchestrator_test database", e)
	}
	schema := "nightly_test_" + strings.ToLower(rand.Text())[:14]
	if _, err := admin.Exec("CREATE SCHEMA " + pq.QuoteIdentifier(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP SCHEMA " + pq.QuoteIdentifier(schema) + " CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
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
	_, e = db.Exec(`CREATE TABLE maintenance_window(singleton bool primary key,window_start time,window_end time);
 INSERT INTO maintenance_window VALUES (true,null,null);CREATE TABLE nightly_benchmarks(model_provider_id integer primary key,enabled bool not null default false,last_run_date date,status text default 'disabled',report jsonb default '[]', workload_id text, optimizer jsonb not null default '{}', updated_at timestamptz not null default now(),recovery jsonb, window_revision integer not null default 0,last_run_window_revision integer not null default 0); INSERT INTO nightly_benchmarks(model_provider_id,window_revision) VALUES(39,4);
 CREATE TABLE models(id integer primary key,name text);INSERT INTO models VALUES (7,'demo');
 CREATE TABLE providers(id int primary key,provider_type text);INSERT INTO providers VALUES(28,'logosnode');
 CREATE TABLE model_provider(id int primary key,model_id int,provider_id int);INSERT INTO model_provider VALUES(39,7,28);
 CREATE TABLE log_entry(id integer primary key,model_id int,privacy_level text,result_status text,environment text,input_payload jsonb,timestamp_request timestamptz default now(), timestamp_response timestamptz default now());
 CREATE TABLE benchmark_workloads(id text primary key,name text,model_id integer,model_name text,provenance text,requests jsonb,request_count integer,created_at timestamptz default now());`)
	if e != nil {
		t.Fatal(e)
	}
	return db
}
func post(m http.Handler, op, token, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", base+op, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	m.ServeHTTP(w, r)
	return w
}
func TestConcurrentWindowEditsAndImmutableSnapshots(t *testing.T) {
	db := isolatedDB(t)
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", "Europe/Berlin")
	t.Setenv("LOGOS_MAINTENANCE_WINDOW_START", "05:00")
	t.Setenv("LOGOS_MAINTENANCE_WINDOW_END", "08:00")
	a := API{DB: db, Secret: "fixture"}
	m := http.NewServeMux()
	a.Routes(m)
	if w := post(m, "window/status", "wrong", "{}"); w.Code != 401 || !strings.Contains(w.Body.String(), "authentication_error") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := post(m, "window/status", "fixture", "{}"); w.Code != 200 || !strings.Contains(w.Body.String(), "05:00") {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := post(m, "window", "fixture", `{"start":"4:00"}`); w.Code != 422 {
		t.Fatal(w.Code)
	}
	if w := post(m, "configure", "fixture", `{"model_provider_id":39,"enabled":true,"expected_enabled":false}`); w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for i := range 2 {
		wg.Go(func() {
			body := fmt.Sprintf(`{"start":"05:0%d","end":"08:01","expected_start":"05:00","expected_end":"08:00"}`, i+1)
			results <- post(m, "window", "fixture", body).Code
		})
	}
	wg.Wait()
	close(results)
	counts := map[int]int{}
	for x := range results {
		counts[x]++
	}
	if counts[200] != 1 || counts[409] != 1 {
		t.Fatal(counts)
	}
	var revision int
	if err := db.QueryRow("SELECT window_revision FROM nightly_benchmarks").Scan(&revision); err != nil || revision != 5 {
		t.Fatal(revision, err)
	}
	v := original(t)
	for i, raw := range v.Input {
		if _, e := db.Exec("INSERT INTO log_entry(id,model_id,privacy_level,result_status,input_payload) VALUES($1,7,'FULL','success',$2)", i+1, string(raw)); e != nil {
			t.Fatal(e)
		}
	}
	query := `{"log_ids":[1,2],"name":"Workload","provenance":"synthetic"}`
	for range 2 {
		w := post(m, "workloads", "fixture", query)
		if w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(v.Snapshot.ID)) || strings.Contains(w.Body.String(), "requests") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := post(m, "configure", "fixture", fmt.Sprintf(`{"model_provider_id":39,"enabled":false,"expected_enabled":false,"workload_id":%q,"expected_workload_id":null}`, v.Snapshot.ID)); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if w := post(m, "configure", "fixture", `{"model_provider_id":39,"enabled":false,"expected_enabled":false,"workload_id":null}`); w.Code != 409 {
		t.Fatal(w.Code, w.Body.String())
	}
	w := post(m, "workloads", "fixture", `{"model_provider_id":39,"lookback_days":1}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "FULL requests") {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, err := db.Exec("UPDATE log_entry SET privacy_level='BASIC' WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if w := post(m, "workloads", "fixture", query); w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	if _, _, e := a.explicit(context.Background(), selection{IDs: []int64{99}, Name: "unknown", Provenance: "synthetic"}); e == nil {
		t.Fatal("missing source row")
	}
}
