package classification

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"testing"

	"logos.local/gateway/minilm"
)

type referenceCase struct {
	Prompt, System string
	Allowed        []int64
	Named          bool
	Threshold      Weights
	Expected       []Candidate
}

func TestPythonCatalogRanking(t *testing.T) {
	var reference struct {
		Models []Model
		Cases  []referenceCase
	}
	data, err := os.ReadFile("testdata/ranking.json")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, &reference); err != nil {
		t.Fatal(err)
	}
	// The named-model path needs no vectors. Run these cases on developer
	// machines even when the pinned weights are available only in CI.
	catalog := &Catalog{models: reference.Models}
	if dir := os.Getenv("LOGOS_ANSWER_ENCODER_DIR"); dir != "" {
		m, err := minilm.Load(dir)
		if err != nil {
			t.Fatal(err)
		}
		catalog, err = NewCatalog(t.Context(), reference.Models, m)
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range reference.Cases {
		t.Run(c.Prompt, func(t *testing.T) {
			if !c.Named && catalog.encoder == nil {
				t.Skip("requires pinned MiniLM weights")
			}
			var allowed map[int64]bool
			if c.Allowed != nil {
				allowed = make(map[int64]bool, len(c.Allowed))
				for _, id := range c.Allowed {
					allowed[id] = true
				}
			}
			got, err := catalog.Rank(t.Context(), Policy{Threshold: c.Threshold, Priority: 5}, allowed, c.Prompt, c.System, c.Named)
			if err != nil || len(got) != len(c.Expected) {
				t.Fatalf("rank = %v, %v; want %v", got, err, c.Expected)
			}
			for i, want := range c.Expected {
				if got[i].ModelID != want.ModelID || got[i].Priority != want.Priority || math.Abs(got[i].Weight-want.Weight) > 1e-5 {
					t.Fatalf("rank %d = %+v, want %+v", i, got[i], want)
				}
			}
		})
	}
}

func TestCancelledRank(t *testing.T) {
	c := Catalog{models: []Model{{ID: 1}}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Rank(ctx, Policy{}, nil, "", "", true); err != context.Canceled {
		t.Fatalf("rank error %v", err)
	}
}
