// Package classification ranks the catalog rows permitted for a request before scheduling.
package classification

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"
	"logos.local/gateway/minilm"
)

type Weights struct {
	Latency, Accuracy, Cost, Quality float64
}

type Model struct {
	ID int64
	Weights
	Tags        *string
	Description string
}

type Policy struct {
	Threshold Weights
	Priority  int
}

type Candidate struct {
	ModelID  int64
	Weight   float64
	Priority int
}

// Catalog is a single immutable model snapshot. Readers may rank requests
// concurrently while a replacement catalog prepares its description vectors.
type Encoder interface {
	Encode(context.Context, string) ([]float32, error)
}

type Catalog struct {
	models  []Model
	encoder Encoder
	vectors map[int64][]float32
}

func NewCatalog(ctx context.Context, models []Model, encoder Encoder) (*Catalog, error) {
	if encoder == nil {
		return nil, fmt.Errorf("a model encoder is required")
	}
	c := &Catalog{models: append([]Model(nil), models...), encoder: encoder, vectors: make(map[int64][]float32, len(models))}
	for i := range c.models {
		m := &c.models[i]
		if m.Tags != nil {
			tags := *m.Tags
			m.Tags = &tags
		}
		v, err := encoder.Encode(ctx, modelText("passage:", m.Description))
		if err != nil {
			return nil, fmt.Errorf("encode description of model %d: %w", m.ID, err)
		}
		c.vectors[m.ID] = v
	}
	return c, nil
}

func modelText(prefix, text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return prefix
	}
	return prefix + " " + norm.NFD.String(text)
}

func adjusted(value, low, high float64) float64 {
	switch value {
	case -1024:
		return low
	case 1024:
		return high
	default:
		return value
	}
}

func thresholds(t Weights, models []Model) Weights {
	if len(models) == 0 {
		return t
	}
	low, high := models[0].Weights, models[0].Weights
	for _, m := range models[1:] {
		low.Latency, high.Latency = min(low.Latency, m.Latency), max(high.Latency, m.Latency)
		low.Accuracy, high.Accuracy = min(low.Accuracy, m.Accuracy), max(high.Accuracy, m.Accuracy)
		low.Cost, high.Cost = min(low.Cost, m.Cost), max(high.Cost, m.Cost)
		low.Quality, high.Quality = min(low.Quality, m.Quality), max(high.Quality, m.Quality)
	}
	return Weights{Latency: adjusted(t.Latency, low.Latency, high.Latency), Accuracy: adjusted(t.Accuracy, low.Accuracy, high.Accuracy),
		Cost: adjusted(t.Cost, low.Cost, high.Cost), Quality: adjusted(t.Quality, low.Quality, high.Quality)}
}

func sigmoid(value, threshold float64) float64 {
	return 1 / (1 + math.Exp(-0.0625*(value-threshold)))
}

func tokenWeight(tags *string, lowerSystem string) float64 {
	if tags == nil {
		return 0
	}
	items := strings.Split(*tags, " ")
	count := 0
	for _, tag := range items {
		if strings.Contains(lowerSystem, strings.ToLower(tag)) {
			count++
		}
	}
	return float64(count) / float64(len(items))
}

// Rank runs the policy and system-prompt stages for a named model too. Only
// semantic ranking is skipped when the caller has already selected a model.
// A nil permission set means all catalog rows, an empty set means none.
func (c *Catalog) Rank(ctx context.Context, policy Policy, allowed map[int64]bool, prompt, system string, skipSemantic bool) ([]Candidate, error) {
	eligible := make([]Model, 0, len(c.models))
	for _, m := range c.models {
		if allowed == nil || allowed[m.ID] {
			eligible = append(eligible, m)
		}
	}
	t := thresholds(policy.Threshold, eligible)
	lowerSystem := strings.ToLower(system)
	var vector []float32
	ranked := make([]Candidate, 0, len(eligible))
	for _, m := range eligible {
		if m.Cost < t.Cost {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		score := 3.4*(sigmoid(m.Latency, t.Latency)+sigmoid(m.Accuracy, t.Accuracy)+sigmoid(m.Quality, t.Quality)) + 1.9*tokenWeight(m.Tags, lowerSystem)
		if !skipSemantic {
			if vector == nil {
				var err error
				vector, err = c.encoder.Encode(ctx, modelText("query:", prompt))
				if err != nil {
					return nil, err
				}
			}
			score += float64(minilm.Dot(vector, c.vectors[m.ID]))
		}
		ranked = append(ranked, Candidate{ModelID: m.ID, Weight: score, Priority: policy.Priority})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].Weight > ranked[j].Weight })
	return ranked, nil
}
