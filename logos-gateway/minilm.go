package main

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
	miniWidth  = 384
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
type miniEncoder struct {
	vocab                   map[string]int
	word, position, segment []float32
	norm                    miniNorm
	layers                  [6]miniLayer
}
type answerEncoder struct {
	once  sync.Once
	model *miniEncoder
	err   error
	slot  chan struct{}
}

func (a *answerEncoder) encode(ctx context.Context, textNFD string) ([]float32, error) {
	a.once.Do(func() {
		a.model, a.err = loadMiniEncoder(configured("LOGOS_ANSWER_ENCODER_DIR", "/usr/share/logos/all-MiniLM-L6-v2"))
		a.slot = make(chan struct{}, 1)
	})
	if a.err != nil {
		return nil, a.err
	}
	select {
	case a.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-a.slot }()
	return a.model.encode(ctx, textNFD)
}

type miniTensor struct {
	Dtype   string
	Shape   []int
	Offsets [2]int64 `json:"data_offsets"`
}

func loadMiniEncoder(dir string) (*miniEncoder, error) {
	vocab, err := os.ReadFile(filepath.Join(dir, "vocab.txt"))
	if err != nil {
		return nil, err
	}
	words := strings.Split(strings.TrimSuffix(string(vocab), "\n"), "\n")
	if len(words) != 30522 {
		return nil, errors.New("invalid MiniLM vocabulary")
	}
	m := &miniEncoder{vocab: make(map[string]int, len(words))}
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
		return miniNorm{read(name+".weight", miniWidth), read(name+".bias", miniWidth)}
	}
	m.word = read("embeddings.word_embeddings.weight", 30522, miniWidth)
	m.position = read("embeddings.position_embeddings.weight", 512, miniWidth)
	m.segment = read("embeddings.token_type_embeddings.weight", 2, miniWidth)
	m.norm = norm("embeddings.LayerNorm")
	for i := range m.layers {
		prefix := "encoder.layer." + strconv.Itoa(i) + "."
		m.layers[i] = miniLayer{
			query: linear(prefix+"attention.self.query", miniWidth, miniWidth), key: linear(prefix+"attention.self.key", miniWidth, miniWidth), value: linear(prefix+"attention.self.value", miniWidth, miniWidth),
			attention: linear(prefix+"attention.output.dense", miniWidth, miniWidth), first: norm(prefix + "attention.output.LayerNorm"),
			expand: linear(prefix+"intermediate.dense", miniWidth, miniFF), contract: linear(prefix+"output.dense", miniFF, miniWidth), second: norm(prefix + "output.LayerNorm"),
		}
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// WordPiece uses the pinned uncased BERT vocabulary. Input has already
// undergone canonical decomposition so that accent stripping covers Unicode.
func (m *miniEncoder) tokenize(text string) []int {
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
func miniDot(a, b []float32) float32 {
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
func (l miniLinear) apply(input []float32, n int) []float32 {
	in := len(input) / n
	out := len(l.bias)
	result := make([]float32, n*out)
	for row, bias := range l.bias {
		w := l.weight[row*in : (row+1)*in]
		for t := 0; t < n; t++ {
			result[t*out+row] = bias + miniDot(w, input[t*in:(t+1)*in])
		}
	}
	return result
}

func (l miniNorm) apply(x, residual []float32) {
	for i := 0; i < len(x); i += miniWidth {
		row := x[i : i+miniWidth]
		var sum float64
		for j, v := range row {
			if residual != nil {
				v += residual[i+j]
				row[j] = v
			}
			sum += float64(v)
		}
		mean := sum / miniWidth
		var ss float64
		for _, v := range row {
			d := float64(v) - mean
			ss += d * d
		}
		inv := 1 / math.Sqrt(ss/miniWidth+1e-12)
		for j, v := range row {
			row[j] = float32((float64(v)-mean)*inv)*l.weight[j] + l.bias[j]
		}
	}
}

func miniAttention(q, k, v []float32, n int) []float32 {
	out := make([]float32, len(q))
	scores := make([]float64, n)
	const width = miniWidth / miniHeads
	scale := 1 / math.Sqrt(width)
	for t := 0; t < n; t++ {
		for head := 0; head < miniWidth; head += width {
			i := t*miniWidth + head
			top := math.Inf(-1)
			for p := 0; p < n; p++ {
				j := p*miniWidth + head
				scores[p] = float64(miniDot(q[i:i+width], k[j:j+width])) * scale
				top = max(top, scores[p])
			}
			total := 0.0
			for p, x := range scores {
				scores[p] = math.Exp(x - top)
				total += scores[p]
			}
			for p, x := range scores {
				factor := float32(x / total)
				j := p*miniWidth + head
				for c := 0; c < width; c++ {
					out[i+c] += factor * v[j+c]
				}
			}
		}
	}
	return out
}

func (m *miniEncoder) encode(ctx context.Context, textNFD string) ([]float32, error) {
	ids := m.tokenize(textNFD)
	n := len(ids)
	x := make([]float32, n*miniWidth)
	for t, id := range ids {
		for j := 0; j < miniWidth; j++ {
			x[t*miniWidth+j] = m.word[id*miniWidth+j] + m.segment[j] + m.position[t*miniWidth+j]
		}
	}
	m.norm.apply(x, nil)
	for _, l := range m.layers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		att := miniAttention(l.query.apply(x, n), l.key.apply(x, n), l.value.apply(x, n), n)
		h := l.attention.apply(att, n)
		l.first.apply(h, x)
		wide := l.expand.apply(h, n)
		for i, a := range wide {
			wide[i] = 0.5 * a * float32(1+math.Erf(float64(a)/math.Sqrt2))
		}
		x = l.contract.apply(wide, n)
		l.second.apply(x, h)
	}
	pool := make([]float32, miniWidth)
	for t := 0; t < n; t++ {
		for j := range pool {
			pool[j] += x[t*miniWidth+j]
		}
	}
	inv := float32(1 / math.Sqrt(float64(miniDot(pool, pool))))
	for j := range pool {
		pool[j] *= inv
	}
	return pool, nil
}
