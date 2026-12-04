package minilm

import "math"

// The second derivative of GELU has magnitude below 0.8. Linear interpolation
// at spacing 1/1024 has a maximum error below 0.8/(8*1024²) before FP32
// rounding. Outside [-8,8] the Gaussian tail is below FP32 precision.
const geluResolution = 1024

var geluTable = func() [16*geluResolution + 1]float32 {
	var values [16*geluResolution + 1]float32
	for i := range values {
		x := float64(i)/geluResolution - 8
		values[i] = float32(x * 0.5 * math.Erfc(-x/math.Sqrt2))
	}
	return values
}()

func gelu(x float32) float32 {
	if x <= -8 {
		return 0
	}
	if x >= 8 {
		return x
	}
	// Non-finite activations propagate without indexing the interpolation table.
	if x != x {
		return x
	}
	scaled := float64(x)*geluResolution + 8*geluResolution
	i := int(scaled)
	return geluTable[i] + float32(scaled-float64(i))*(geluTable[i+1]-geluTable[i])
}
