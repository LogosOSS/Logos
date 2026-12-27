package nightly

import (
	"os"
	"testing"
)

func TestTransactionalRoundSelectionMatchesReferenceForCachedAndInterruptedRounds(t *testing.T) {
	b, e := os.ReadFile("testdata/rounds.json")
	if e != nil {
		t.Fatal(e)
	}
	var cases []struct {
		Runs                      []measurement
		Report                    []data
		Search, Optimizer, Result data
	}
	if e = decode(b, &cases); e != nil {
		t.Fatal(e)
	}
	if len(cases) != 5 {
		t.Fatal("missing source cases")
	}
	db := isolatedDB(t)
	if _, e = db.Exec("CREATE TABLE model_provider_benchmarks(id int primary key,model_provider_id int,configuration jsonb,metrics jsonb,sample_size int)"); e != nil {
		t.Fatal(e)
	}
	for i, c := range cases {
		tx, e := db.BeginTx(t.Context(), nil)
		if e != nil {
			t.Fatal(e)
		}
		for _, m := range c.Runs {
			config, e := asJSON(m.Configuration)
			if e != nil {
				t.Fatal(e)
			}
			metrics, e := asJSON(m.Metrics)
			if e != nil {
				t.Fatal(e)
			}
			if _, e = tx.Exec("INSERT INTO model_provider_benchmarks VALUES($1,39,$2::jsonb,$3::jsonb,$4)", m.ID, config, metrics, m.SampleSize); e != nil {
				t.Fatal(e)
			}
		}
		state, result, e := roundSummary(t.Context(), tx, 39, c.Search, c.Report)
		if result == nil {
			result = data{}
		}
		if e != nil || !equal(state, c.Optimizer) || !equal(result, c.Result) {
			t.Fatalf("case %d: error=%v\noptimizer=%v want %v\nresult=%v want %v", i, e, state, c.Optimizer, result, c.Result)
		}
		if e = tx.Rollback(); e != nil {
			t.Fatal(e)
		}
	}
}

func TestExactWireNumbersAndServingSettings(t *testing.T) {
	for _, c := range []struct {
		a, b  string
		equal bool
	}{
		{`{"x":[1,1e1,-0e1000000000]}`, `{"x":[1.00,10,0]}`, true},
		{`9007199254740993`, `9007199254740992`, false},
		{`1e9999999999999999999999`, `10e9999999999999999999998`, true},
		{`1`, `"1"`, false}, {`{"x":null}`, `{"y":null}`, false},
	} {
		var a, b any
		if decode([]byte(c.a), &a) != nil || decode([]byte(c.b), &b) != nil || sameJSON(a, b) != c.equal {
			t.Fatal(c)
		}
	}
}
