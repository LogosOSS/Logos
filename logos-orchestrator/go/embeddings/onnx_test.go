//go:build cgo

package embeddings

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestNativeEncoderLifecycle(t *testing.T) {
	dir := os.Getenv("LOGOS_ENCODER_DIR")
	if dir == "" {
		t.Skip("requires pinned ONNX runtime and model")
	}
	graph := filepath.Join(dir, "encoder.onnx")
	lib := filepath.Join(dir, "libonnxruntime.so")
	open := func() *Encoder {
		e, err := Open(dir, graph, lib, 2)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := open()
	defer e.Close()
	second := open()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := second.Encode(ctx, "q"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Encode(t.Context(), "q"); err == nil {
		t.Fatal("closed encoder still readable")
	}
	var group sync.WaitGroup
	for i := 0; i < 4; i++ {
		group.Go(func() {
			vector, err := e.Encode(t.Context(), "query: Where is my package?")
			if err != nil {
				t.Error(err)
				return
			}
			var norm float64
			for _, v := range vector {
				norm += float64(v * v)
			}
			if len(vector) != 384 || math.Abs(norm-1) > 1e-5 {
				t.Errorf("unexpected vector shape or norm: %d, %g", len(vector), norm)
			}
		})
	}
	group.Wait()
	if _, err := Open(dir, "bad", lib, 2); err == nil {
		t.Fatal("missing graph accepted")
	}
	if _, err := Open(dir, graph, lib, 0); err == nil {
		t.Fatal("zero threads accepted")
	}
	if _, err := Open(dir, graph, lib+"2", 2); err == nil {
		t.Fatal("multiple runtime libraries accepted")
	}
}
