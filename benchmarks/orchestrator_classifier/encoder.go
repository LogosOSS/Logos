// The classifier replay uses the same encoder as catalog selection.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"logos.local/gateway/minilm"
)

type question struct {
	Text, NFD string
	IDs       []int
}

func run() error {
	model, err := minilm.Load(os.Getenv("MODEL_DIR"))
	if err != nil {
		return err
	}
	data, err := os.ReadFile(os.Getenv("CORPUS"))
	if err != nil {
		return err
	}
	var questions []question
	if err := json.Unmarshal(data, &questions); err != nil {
		return err
	}
	out := json.NewEncoder(os.Stdout)
	for round := -2; round < 24; round++ {
		for i, q := range questions {
			start := time.Now()
			vector, err := model.Encode(context.Background(), "query: "+q.NFD)
			elapsed := time.Since(start)
			if err != nil {
				return err
			}
			if round >= 0 {
				if err := out.Encode(struct {
					Case   int
					Micros int64
					Vector []float32
				}{i, elapsed.Microseconds(), vector}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
