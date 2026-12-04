package nightly

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"testing"
)

func TestAdaptivePlansMatchOriginalWorkerLimitsAndAttemptHistory(t *testing.T) {
	f, e := os.Open("testdata/options.json.gz")
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	z, e := gzip.NewReader(f)
	if e != nil {
		t.Fatal(e)
	}
	defer z.Close()
	b, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	var cases []struct {
		Current, Incumbent, Limits, Options data
		Attempted                           []data
		Expected                            []data
	}
	if e = decode(b, &cases); e != nil {
		t.Fatal(e)
	}
	if len(cases) < 8 {
		t.Fatal(len(cases))
	}
	for i, c := range cases {
		got := candidates(c.Current, c.Incumbent, c.Attempted, c.Limits, c.Options)
		b, e = json.Marshal(got)
		if e != nil {
			t.Fatal(e)
		}
		var actual []data
		decode(b, &actual)
		if !reflect.DeepEqual(actual, c.Expected) {
			t.Fatalf("case %d: %s vs %v", i, b, c.Expected)
		}
	}
}
