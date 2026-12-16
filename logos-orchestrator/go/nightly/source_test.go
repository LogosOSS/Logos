package nightly

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestFrozenSourceIsImmutableAcrossConcurrentClaims(t *testing.T) {
	db := isolatedDB(t)
	ctx := context.Background()
	a := API{DB: db}
	t.Setenv("LOGOS_MAINTENANCE_TIMEZONE", "Europe/Berlin")
	t.Setenv("LOGOS_MAINTENANCE_WINDOW_START", "05:00")
	t.Setenv("LOGOS_MAINTENANCE_WINDOW_END", "08:00")
	t.Setenv("LOGOS_NIGHTLY_REQUEST_USERNAME", "Ada")
	_, e := db.Exec(`CREATE TABLE automatic_benchmark_request_sources(day date,username text,user_id int, cutoff timestamptz not null,requests jsonb,error text,primary key(day,username));CREATE TABLE users(id int primary key,username text);INSERT INTO users VALUES(12,'Ada');ALTER TABLE log_entry ADD user_id int;
 UPDATE nightly_benchmarks SET enabled=true;
 INSERT INTO log_entry(id,model_id,user_id,privacy_level,result_status,input_payload,timestamp_request,timestamp_response)
 SELECT i,7,12,'FULL','success','{"messages":[{"role":"user","content":"approved fixture"}],"api_key":"do not persist"}','2025-01-01','2025-01-01' FROM generate_series(1,120)i;`)
	if e != nil {
		t.Fatal(e)
	}
	now := time.Date(2026, 1, 1, 5, 0, 0, 0, time.UTC)
	if allowed, e := a.canStart(ctx, now); e != nil || !allowed {
		t.Fatal(allowed, e)
	}
	if allowed, e := a.canStart(ctx, now.Add(2*time.Hour)); e != nil || allowed {
		t.Fatal(allowed, e)
	}
	if state, err := a.policy(ctx, &now); err != nil || state["ready"] != false || state["cutoff"] != nil {
		t.Fatal(state, err)
	}
	var wg sync.WaitGroup
	results := make(chan string, 2)
	for range 2 {
		wg.Go(func() {
			m, source, e := a.frozenFor(ctx, target{Model: 7, Name: "demo"}, now)
			if e != nil || source["user_id"] != int64(12) || m.Count != 100 {
				t.Error(m, source, e)
				return
			}
			results <- m.ID
		})
	}
	wg.Wait()
	close(results)
	var id string
	for x := range results {
		if id != "" && id != x {
			t.Fatal(id, x)
		}
		id = x
	}
	if _, e := db.Exec("UPDATE log_entry SET privacy_level='BASIC'"); e != nil {
		t.Fatal(e)
	}
	m, _, e := a.frozenFor(ctx, target{Model: 7, Name: "demo"}, now)
	if e != nil || m.ID != id {
		t.Fatal(m, e)
	}
	if state, err := a.policy(ctx, &now); err != nil || state["ready"] != true || state["user_id"] != int64(12) || state["request_count"] != 100 || state["error"] != nil {
		t.Fatal(state, err)
	}
	later := now.Add(24 * time.Hour)
	s, e := a.freeze(ctx, later, false)
	if e != nil || !s.Problem.Valid || s.Problem.String != "Only 0 of 100 successful FULL requests exist before the nightly cutoff" {
		t.Fatal(s, e)
	}
	if state, err := a.policy(ctx, &later); err != nil || state["ready"] != false || state["error"] != s.Problem.String {
		t.Fatal(state, err)
	}
	if _, e := db.Exec("UPDATE log_entry SET privacy_level='FULL'"); e != nil {
		t.Fatal(e)
	}
	s, e = a.freeze(ctx, later, true)
	if e != nil || !s.Problem.Valid || s.Requests != nil {
		t.Fatal(s, e)
	}
	var clean bool
	if e := db.QueryRow("SELECT bool_and(requests::text NOT LIKE '%do not persist%') FROM automatic_benchmark_request_sources WHERE requests IS NOT NULL").Scan(&clean); e != nil || !clean {
		t.Fatal(clean, e)
	}
}
