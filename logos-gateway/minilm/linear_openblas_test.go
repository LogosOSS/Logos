//go:build openblas && cgo

package minilm

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestStridedAttentionMatchesScalar(t *testing.T) {
	random := rand.New(rand.NewPCG(73, 24))
	for _, n := range []int{2, 24, 75, 256} {
		q, k, v := make([]float32, n*Width), make([]float32, n*Width), make([]float32, n*Width)
		for i := range q {
			q[i] = 8 * (random.Float32() - 0.5)
			k[i] = 4 * (random.Float32() - 0.5)
			v[i] = random.Float32() - 0.5
		}
		got, want := make([]float32, len(q)), make([]float32, len(q))
		scratch := workspace{scores: make([]float64, n)}
		scalarAttention(q, k, v, want, scratch.scores, n)
		attend(q, k, v, got, &scratch, n)
		for i, x := range got {
			if diff := math.Abs(float64(x - want[i])); math.IsNaN(diff) || diff > 1e-5 {
				t.Fatalf("%d-token attention coordinate %d differs by %g", n, i, diff)
			}
		}
	}
}
