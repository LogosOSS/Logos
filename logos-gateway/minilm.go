package main

import (
	"context"
	"sync"

	"logos.local/gateway/minilm"
)

type answerEncoder struct {
	once  sync.Once
	model *minilm.Model
	err   error
	slot  chan struct{}
}

func (a *answerEncoder) encode(ctx context.Context, textNFD string) ([]float32, error) {
	a.once.Do(func() {
		a.model, a.err = minilm.Load(configured("LOGOS_ANSWER_ENCODER_DIR", "/usr/share/logos/all-MiniLM-L6-v2"))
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
	return a.model.Encode(ctx, textNFD)
}
