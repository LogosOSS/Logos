package minilm

import (
	"math"
	"testing"
)

func TestGELUAccuracy(t *testing.T) {
	// Sample inside each grid cell, including both tails.
	for i := -10 * 8192; i <= 10*8192; i++ {
		x := float64(i) / 8192
		want := float32(0.5 * x * math.Erfc(-x/math.Sqrt2))
		got := gelu(float32(x))
		if math.Abs(float64(got-want)) > 5e-7 {
			t.Fatalf("GELU(%g) = %g; reference %g", x, got, want)
		}
	}
	if !math.IsNaN(float64(gelu(float32(math.NaN())))) {
		t.Error("NaN did not propagate")
	}
}
