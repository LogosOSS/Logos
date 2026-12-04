//go:build openblas && cgo

package minilm

// #cgo LDFLAGS: -lopenblas
// #include <cblas.h>
import "C"

import (
	"math"
	"slices"
	"unsafe"
)

// Each row is a token. The weight file stores one row per output feature.
func (l miniLinear) apply(input, result []float32, n int) {
	in, out := len(input)/n, len(l.bias)
	C.cblas_sgemm(C.CblasRowMajor, C.CblasNoTrans, C.CblasTrans, C.int(n), C.int(out), C.int(in), 1,
		(*C.float)(unsafe.Pointer(&input[0])), C.int(in),
		(*C.float)(unsafe.Pointer(&l.weight[0])), C.int(in), 0,
		(*C.float)(unsafe.Pointer(&result[0])), C.int(out))
	for i := 0; i < len(result); i += out {
		for j, bias := range l.bias {
			result[i+j] += bias
		}
	}
}

// Each attention head uses strided views of the original token rows. Reuse
// one score matrix between heads and write each result into its output columns.
func attend(q, k, v, out []float32, scratch *workspace, n int) {
	if n < 24 {
		scalarAttention(q, k, v, out, scratch.scores, n)
		return
	}
	const headWidth = Width / miniHeads
	scores := slices.Grow(scratch.probabilities[:0], n*n)[:n*n]
	scratch.probabilities = scores
	for head := 0; head < Width; head += headWidth {
		C.cblas_sgemm(C.CblasRowMajor, C.CblasNoTrans, C.CblasTrans, C.int(n), C.int(n), headWidth, C.float(1/math.Sqrt(headWidth)),
			(*C.float)(unsafe.Pointer(&q[head])), Width, (*C.float)(unsafe.Pointer(&k[head])), Width, 0,
			(*C.float)(unsafe.Pointer(&scores[0])), C.int(n))
		for row := 0; row < len(scores); row += n {
			values := scores[row : row+n]
			top := slices.Max(values)
			var total float64
			for j, x := range values {
				values[j] = attentionExp(x - top)
				total += float64(values[j])
			}
			scale := float32(1 / total)
			for j := range values {
				values[j] *= scale
			}
		}
		C.cblas_sgemm(C.CblasRowMajor, C.CblasNoTrans, C.CblasNoTrans, C.int(n), headWidth, C.int(n), 1,
			(*C.float)(unsafe.Pointer(&scores[0])), C.int(n), (*C.float)(unsafe.Pointer(&v[head])), Width, 0,
			(*C.float)(unsafe.Pointer(&out[head])), Width)
	}
}

// Softmax subtracts its row maximum, so its exponents are nonpositive.
// Reduce to intervals of 1/16 and approximate the small residual by the
// fourth-order Taylor series. Its relative truncation error is under 1e-8.
var expSteps = func() [1025]float32 {
	var values [1025]float32
	for i := range values {
		values[i] = float32(math.Exp(-float64(i) / 16))
	}
	return values
}()

func attentionExp(x float32) float32 {
	if x <= -64 {
		return 0
	}
	if math.IsNaN(float64(x)) {
		return x
	}
	step := int(-x * 16)
	residual := x + float32(step)/16
	return expSteps[step] * (1 + residual*(1+residual*(0.5+residual*(1.0/6+residual/24))))
}
