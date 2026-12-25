package effort

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestScaleDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		text     string
		accepted Scale
	}{
		{"reasoning effort: supported values are: high, medium, low", Scale{"high": true, "medium": true, "low": true}},
		{"effort. Supported types are xhigh (default), medium, and low", Scale{"xhigh": true, "medium": true, "low": true}},
		{"effort expected one of ('xhigh','high','low','off')", Scale{"xhigh": true, "high": true, "low": true}},
		{`{"message":"effort. supported levels: high, LOW","other":"minimal"}`, Scale{"high": true, "low": true}},
		{"", nil}, {"supported levels: high", nil}, {"maximum context length is 32768", nil}, {"missing effort", nil}, {"effort. supported values: none, off", nil},
	} {
		if got := Rejection([]byte(tc.text)); !maps.Equal(got, tc.accepted) {
			t.Errorf("%q => %v, want %v", tc.text, got, tc.accepted)
		}
	}
}

func TestAllEffortScales(t *testing.T) {
	levels := []string{"minimal", "low", "medium", "high", "xhigh", "max"}
	if !slices.Equal(effortLevels, levels) {
		t.Fatalf("unexpected effort vocabulary: %v", effortLevels)
	}
	for mask := 1; mask < 1<<len(levels); mask++ {
		var accepted []string
		for i, name := range levels {
			if mask&(1<<i) != 0 {
				accepted = append(accepted, name)
			}
		}
		s := Rejection([]byte("effort. supported levels: " + strings.Join(accepted, ", ")))
		for i, value := range levels {
			want := accepted[len(accepted)-1]
			for _, candidate := range accepted {
				if slices.Index(levels, candidate) >= i {
					want = candidate
					break
				}
			}
			if got := s.Level(value); got != want {
				t.Errorf("%v mapped %s to %s, expected %s", accepted, value, got, want)
			}
		}
		if s.Level("none") != "none" || s.Level("future") != s.Level("high") {
			t.Errorf("special values on %v", s)
		}
	}
}

func TestEffortLocations(t *testing.T) {
	s := Scale{"high": true, "low": true}
	cases := []struct{ input, output, active string }{
		{`{"output_config":{"effort":"max"}}`, `{"output_config":{"effort":"high"}}`, "high"},
		{`{"reasoning_effort":"minimal"}`, `{"reasoning_effort":"low"}`, "low"},
		{`{"reasoning":{"effort":"xhigh","summary":"auto"}}`, `{"reasoning":{"effort":"high","summary":"auto"}}`, "high"},
		{`{"chat_template_kwargs":{"reasoning_effort":" high "}}`, `{"chat_template_kwargs":{"reasoning_effort":"high"}}`, "high"},
		{`{"chat_template_kwargs":{"reasoning_effort":"low"},"output_config":{"effort":"max"},"reasoning":{"effort":"medium"},"reasoning_effort":"max"}`, `{"chat_template_kwargs":{"reasoning_effort":"low"},"output_config":{"effort":"high"},"reasoning":{"effort":"high"},"reasoning_effort":"high"}`, "low"},
		{`{"reasoning_effort":"future"}`, `{"reasoning_effort":"high"}`, "high"},
		{`{"reasoning_effort":"none"}`, "", "none"}, {`{"reasoning_effort":"high"}`, "", "high"},
		{`{"output_config":42,"reasoning":null,"reasoning_effort":true}`, "", ""},
		{`{"messages":[]}`, "", ""}, {`{"_logos_multipart":{"fields":[],"files":[]}}`, "", ""},
	}
	for i, tc := range cases {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			var p map[string]any
			if err := json.Unmarshal([]byte(tc.input), &p); err != nil {
				t.Fatal(err)
			}
			if _, changed := Scale(nil).Apply(p); changed {
				t.Fatal("empty scale rewrote payload")
			}
			got, changed := s.Apply(p)
			want := tc.output
			if want == "" {
				want = tc.input
			}
			if raw, err := json.Marshal(p); err != nil || string(raw) != want || got != tc.active || changed != (tc.output != "") {
				t.Errorf("got %s, effort %q changed %t (%v)", raw, got, changed, err)
			}
		})
	}
}

func TestEffortScaleChanges(t *testing.T) {
	var c Cache[string]
	var changed atomic.Int32
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if c.Learn("model", Scale{"high": true}) {
				changed.Add(1)
			}
		})
	}
	wg.Wait()
	if changed.Load() != 1 || c.Load("other") != nil || c.Learn("model", nil) || !c.Learn("model", Scale{"low": true}) || c.Load("model").Level("high") != "low" {
		t.Fatal("concurrent learning or replacement failed")
	}
}
