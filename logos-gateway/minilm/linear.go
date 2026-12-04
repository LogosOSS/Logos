//go:build !openblas || !cgo

package minilm

func (l miniLinear) apply(input, result []float32, n int) {
	in := len(input) / n
	out := len(l.bias)
	for row, bias := range l.bias {
		w := l.weight[row*in : (row+1)*in]
		for t := 0; t < n; t++ {
			result[t*out+row] = bias + Dot(w, input[t*in:(t+1)*in])
		}
	}
}

func attend(q, k, v, out []float32, scratch *workspace, n int) {
	scalarAttention(q, k, v, out, scratch.scores, n)
}
