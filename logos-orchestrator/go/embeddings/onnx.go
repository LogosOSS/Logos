//go:build cgo

// Package embeddings runs the pinned FP32 MiniLM graph in ONNX Runtime.
package embeddings

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"

	ort "github.com/yalue/onnxruntime_go"
	"logos.local/gateway/minilm"
)

var runtimeState struct {
	sync.Mutex
	library string
	users   int
}

func acquireRuntime(library string) error {
	runtimeState.Lock()
	defer runtimeState.Unlock()
	if runtimeState.users > 0 && runtimeState.library != library {
		return errors.New("ONNX Runtime already initialized from another library")
	}
	if runtimeState.users == 0 {
		ort.SetSharedLibraryPath(library)
		if err := ort.InitializeEnvironment(); err != nil {
			return err
		}
		runtimeState.library = library
	}
	runtimeState.users++
	return nil
}
func releaseRuntime() {
	runtimeState.Lock()
	defer runtimeState.Unlock()
	runtimeState.users--
	if runtimeState.users == 0 {
		_ = ort.DestroyEnvironment()
		runtimeState.library = ""
	}
}

type Encoder struct {
	mu        sync.RWMutex
	tokenizer *minilm.Tokenizer
	session   *ort.DynamicAdvancedSession
}

// Open constructs one reusable session for a revision-matched graph and vocabulary.
func Open(vocabDir, graph, library string, threads int) (*Encoder, error) {
	if threads < 1 {
		return nil, errors.New("encoder thread count must be positive")
	}
	t, err := minilm.LoadTokenizer(vocabDir)
	if err != nil {
		return nil, err
	}
	if err = acquireRuntime(library); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			releaseRuntime()
		}
	}()
	opts, err := ort.NewSessionOptions()
	if err != nil {
		return nil, err
	}
	defer opts.Destroy()
	if err = opts.SetIntraOpNumThreads(threads); err != nil {
		return nil, err
	}
	s, err := ort.NewDynamicAdvancedSession(filepath.Clean(graph), []string{"input_ids", "attention_mask", "token_type_ids"}, []string{"last_hidden_state"}, opts)
	if err != nil {
		return nil, err
	}
	ok = true
	return &Encoder{tokenizer: t, session: s}, nil
}

func (e *Encoder) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.session == nil {
		return nil
	}
	err := e.session.Destroy()
	e.session = nil
	releaseRuntime()
	return err
}

func (e *Encoder) Encode(ctx context.Context, textNFD string) ([]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.session == nil {
		return nil, errors.New("encoder is closed")
	}
	ids := e.tokenizer.Tokenize(textNFD)
	tokens := make([]int64, len(ids))
	mask := make([]int64, len(ids))
	for i, id := range ids {
		tokens[i] = int64(id)
		mask[i] = 1
	}
	shape := ort.NewShape(1, int64(len(ids)))
	inputs := make([]ort.Value, 0, 3)
	defer func() {
		for _, v := range inputs {
			_ = v.Destroy()
		}
	}()
	for _, data := range [][]int64{tokens, mask, make([]int64, len(ids))} {
		value, err := ort.NewTensor(shape, data)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, value)
	}
	hidden, err := ort.NewEmptyTensor[float32](ort.NewShape(1, int64(len(ids)), minilm.Width))
	if err != nil {
		return nil, err
	}
	defer hidden.Destroy()
	run, err := ort.NewRunOptions()
	if err != nil {
		return nil, err
	}
	defer run.Destroy()
	finished := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = run.Terminate(); close(finished) })
	err = e.session.RunWithOptions(inputs, []ort.Value{hidden}, run)
	if !stop() {
		<-finished
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("run MiniLM: %w", err)
	}
	pooled := make([]float32, minilm.Width)
	for i := 0; i < len(hidden.GetData()); i += minilm.Width {
		for j, val := range hidden.GetData()[i : i+minilm.Width] {
			pooled[j] += val
		}
	}
	var norm float64
	for _, v := range pooled {
		norm += float64(v * v)
	}
	inv := float32(1 / math.Sqrt(norm))
	for i := range pooled {
		pooled[i] *= inv
	}
	return pooled, nil
}
