// Package minilm runs the pinned all-MiniLM-L6-v2 encoder on CPU.
package minilm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// all-MiniLM-L6-v2 is also the encoder used when populating answer_cache.
// Its BERT encoder uses six FP32 transformer blocks, mean pooling over all
// non-padding positions (including CLS and SEP), and unit-length output.
const (
	Width      = 384
	miniFF     = 1536
	miniHeads  = 12
	miniTokens = 256
)

type miniLinear struct{ weight, bias []float32 }
type miniNorm struct{ weight, bias []float32 }
type miniLayer struct {
	query, key, value, attention, expand, contract miniLinear
	first, second                                  miniNorm
}

// Model contains the WordPiece vocabulary and immutable FP32 model weights.
type Model struct {
	vocab                   map[string]int
	word, position, segment []float32
	norm                    miniNorm
	layers                  [6]miniLayer
	scratch                 sync.Pool
}
type miniTensor struct {
	Dtype   string
	Shape   []int
	Offsets [2]int64 `json:"data_offsets"`
}

// Load reads model.safetensors and vocab.txt from the same model revision.
func Load(dir string) (*Model, error) {
	vocab, err := os.ReadFile(filepath.Join(dir, "vocab.txt"))
	if err != nil {
		return nil, err
	}
	words := strings.Split(strings.TrimSuffix(string(vocab), "\n"), "\n")
	if len(words) != 30522 {
		return nil, errors.New("invalid MiniLM vocabulary")
	}
	m := &Model{vocab: make(map[string]int, len(words))}
	for i, s := range words {
		m.vocab[s] = i
	}
	file, err := os.Open(filepath.Join(dir, "model.safetensors"))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var n uint64
	if err = binary.Read(file, binary.LittleEndian, &n); err != nil || n > 1<<20 {
		return nil, errors.New("invalid MiniLM tensor header")
	}
	header := make([]byte, n)
	if _, err = io.ReadFull(file, header); err != nil {
		return nil, err
	}
	var entries map[string]json.RawMessage
	if err = json.Unmarshal(header, &entries); err != nil {
		return nil, err
	}
	chunk := make([]byte, 64<<10)
	read := func(name string, shape ...int) []float32 {
		if err != nil {
			return nil
		}
		var meta miniTensor
		size := 1
		for _, d := range shape {
			size *= d
		}
		if json.Unmarshal(entries[name], &meta) != nil || meta.Dtype != "F32" || !slices.Equal(meta.Shape, shape) || meta.Offsets[0] < 0 || meta.Offsets[1]-meta.Offsets[0] != int64(size*4) {
			err = fmt.Errorf("invalid MiniLM tensor %s", name)
			return nil
		}
		out := make([]float32, size)
		reader := io.NewSectionReader(file, int64(n)+8+meta.Offsets[0], int64(size)*4)
		for i := 0; i < size; {
			buf := chunk[:min(len(chunk), 4*(size-i))]
			if _, err = io.ReadFull(reader, buf); err != nil {
				return nil
			}
			for j := 0; j < len(buf); j += 4 {
				out[i] = math.Float32frombits(binary.LittleEndian.Uint32(buf[j:]))
				i++
			}
		}
		return out
	}
	linear := func(name string, in, out int) miniLinear {
		return miniLinear{read(name+".weight", out, in), read(name+".bias", out)}
	}
	norm := func(name string) miniNorm {
		return miniNorm{read(name+".weight", Width), read(name+".bias", Width)}
	}
	m.word = read("embeddings.word_embeddings.weight", 30522, Width)
	m.position = read("embeddings.position_embeddings.weight", 512, Width)
	m.segment = read("embeddings.token_type_embeddings.weight", 2, Width)
	m.norm = norm("embeddings.LayerNorm")
	for i := range m.layers {
		prefix := "encoder.layer." + strconv.Itoa(i) + "."
		m.layers[i] = miniLayer{
			query: linear(prefix+"attention.self.query", Width, Width), key: linear(prefix+"attention.self.key", Width, Width), value: linear(prefix+"attention.self.value", Width, Width),
			attention: linear(prefix+"attention.output.dense", Width, Width), first: norm(prefix + "attention.output.LayerNorm"),
			expand: linear(prefix+"intermediate.dense", Width, miniFF), contract: linear(prefix+"output.dense", miniFF, Width), second: norm(prefix + "output.LayerNorm"),
		}
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// WordPiece uses the pinned uncased BERT vocabulary. Input has already
// undergone canonical decomposition so that accent stripping covers Unicode.
func (m *Model) Tokenize(text string) []int {
	ids := []int{101}
	var word []rune
	flush := func() {
		if len(word) == 0 {
			return
		}
		start := len(ids)
		if len(word) <= 100 {
			for left := 0; left < len(word); {
				end := len(word)
				for ; end > left; end-- {
					part := string(word[left:end])
					if left > 0 {
						part = "##" + part
					}
					if id, ok := m.vocab[part]; ok {
						ids = append(ids, id)
						break
					}
				}
				if end == left {
					ids = append(ids[:start], 100)
					break
				}
				left = end
			}
		} else {
			ids = append(ids, 100)
		}
		word = word[:0]
	}
	for len(text) > 0 && len(ids) < miniTokens-1 {
		if text[0] == '[' {
			special := ""
			for _, s := range []string{"[PAD]", "[UNK]", "[CLS]", "[SEP]", "[MASK]"} {
				if strings.HasPrefix(text, s) {
					special = s
					break
				}
			}
			if special != "" {
				flush()
				ids = append(ids, m.vocab[special])
				text = text[len(special):]
				continue
			}
		}
		r, n := utf8.DecodeRuneInString(text)
		text = text[n:]
		switch {
		case unicode.IsSpace(r):
			flush()
		case r == 0 || r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Mn, r):
		case unicode.IsPunct(r) || (r >= 33 && r <= 47) || (r >= 58 && r <= 64) || (r >= 91 && r <= 96) || (r >= 123 && r <= 126) || bertChinese(r):
			flush()
			if id, ok := m.vocab[string(r)]; ok {
				ids = append(ids, id)
			} else {
				ids = append(ids, 100)
			}
		default:
			if len(word) <= 100 {
				word = append(word, unicode.ToLower(r))
			}
		}
	}
	flush()
	return append(ids[:min(len(ids), miniTokens-1)], 102)
}
func bertChinese(r rune) bool {
	return 0x4e00 <= r && r <= 0x9fff || 0x3400 <= r && r <= 0x4dbf || 0x20000 <= r && r <= 0x2a6df || 0x2a700 <= r && r <= 0x2b73f ||
		0x2b740 <= r && r <= 0x2b81f || 0x2b820 <= r && r <= 0x2ceaf || 0xf900 <= r && r <= 0xfaff || 0x2f800 <= r && r <= 0x2fa1f
}
func Dot(a, b []float32) float32 {
	var s0, s1, s2, s3 float32
	b = b[:len(a)]
	for i := 0; i < len(a)-3; i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	return (s0 + s1) + (s2 + s3)
}
func (l miniNorm) apply(x, residual []float32) {
	for i := 0; i < len(x); i += Width {
		row := x[i : i+Width]
		var sum float64
		for j, v := range row {
			if residual != nil {
				v += residual[i+j]
				row[j] = v
			}
			sum += float64(v)
		}
		mean := sum / Width
		var ss float64
		for _, v := range row {
			d := float64(v) - mean
			ss += d * d
		}
		inv := 1 / math.Sqrt(ss/Width+1e-12)
		for j, v := range row {
			row[j] = float32((float64(v)-mean)*inv)*l.weight[j] + l.bias[j]
		}
	}
}

func scalarAttention(q, k, v, out []float32, scores []float64, n int) {
	clear(out)
	const width = Width / miniHeads
	scale := 1 / math.Sqrt(width)
	for t := 0; t < n; t++ {
		for head := 0; head < Width; head += width {
			i := t*Width + head
			top := math.Inf(-1)
			for p := 0; p < n; p++ {
				j := p*Width + head
				scores[p] = float64(Dot(q[i:i+width], k[j:j+width])) * scale
				top = max(top, scores[p])
			}
			total := 0.0
			for p, x := range scores {
				scores[p] = math.Exp(x - top)
				total += scores[p]
			}
			for p, x := range scores {
				factor := float32(x / total)
				j := p*Width + head
				for c := 0; c < width; c++ {
					out[i+c] += factor * v[j+c]
				}
			}
		}
	}
}

type workspace struct {
	activations   []float32
	scores        []float64
	probabilities []float32
}

// Encode takes canonically decomposed text with its query or passage prefix.
func (m *Model) Encode(ctx context.Context, textNFD string) ([]float32, error) {
	ids := m.Tokenize(textNFD)
	n := len(ids)
	// One set of activations suffices for all six layers. A concurrent call
	// owns its own workspace until it has copied the pooled output.
	scratch, _ := m.scratch.Get().(*workspace)
	if scratch == nil {
		scratch = new(workspace)
	}
	defer m.scratch.Put(scratch)
	width := n * Width
	size := 6*width + n*miniFF
	scratch.activations = slices.Grow(scratch.activations[:0], size)[:size]
	scratch.scores = slices.Grow(scratch.scores[:0], n)[:n]
	a := scratch.activations
	x, q, k, v := a[:width], a[width:2*width], a[2*width:3*width], a[3*width:4*width]
	att, h, wide := a[4*width:5*width], a[5*width:6*width], a[6*width:]
	for t, id := range ids {
		for j := 0; j < Width; j++ {
			x[t*Width+j] = m.word[id*Width+j] + m.segment[j] + m.position[t*Width+j]
		}
	}
	m.norm.apply(x, nil)
	for _, l := range m.layers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		l.query.apply(x, q, n)
		l.key.apply(x, k, n)
		l.value.apply(x, v, n)
		attend(q, k, v, att, scratch, n)
		l.attention.apply(att, h, n)
		l.first.apply(h, x)
		l.expand.apply(h, wide, n)
		for i, a := range wide {
			wide[i] = gelu(a)
		}
		l.contract.apply(wide, x, n)
		l.second.apply(x, h)
	}
	pool := make([]float32, Width)
	for t := 0; t < n; t++ {
		for j := range pool {
			pool[j] += x[t*Width+j]
		}
	}
	inv := float32(1 / math.Sqrt(float64(Dot(pool, pool))))
	for j := range pool {
		pool[j] *= inv
	}
	return pool, nil
}
