// The CPU replay uses the same three question payload and model responses as the Python reference.
package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"logos.local/orchestrator/systemone"
)

func completion(_ context.Context, payload map[string]any) (int, json.RawMessage) {
	ids := payload["allowed_token_ids"].([]int)
	values := map[string]float64{}
	for i, x := range ids {
		values["token_id:"+strconv.Itoa(x)] = -(float64(i) + 0.1)
	}
	b, err := json.Marshal(map[string]any{"choices": []any{map[string]any{"logprobs": map[string]any{"top_logprobs": []any{values}}}}, "usage": map[string]int{"prompt_tokens": 13, "completion_tokens": 1}})
	if err != nil {
		panic(err)
	}
	return 200, b
}

func main() {
	input := flag.String("golden", "", "Python contract vectors")
	output := flag.String("output", "", "compressed samples")
	count := flag.Int("samples", 300, "number of measured calls")
	flag.Parse()
	b, err := os.ReadFile(*input)
	if err != nil {
		panic(err)
	}
	var fixture struct {
		Request  json.RawMessage
		Response struct{ Model string }
	}
	if err := json.Unmarshal(b, &fixture); err != nil {
		panic(err)
	}
	// Match the Python replay's compact request, while preserving criterion order.
	var raw json.RawMessage = fixture.Request
	buf, err := json.Marshal(raw)
	if err != nil {
		panic(err)
	}
	samples := make([]int64, 0, *count)
	for i := -10; i < *count; i++ {
		started := time.Now()
		reply, err := systemone.Answer(context.Background(), fixture.Response.Model, buf, completion)
		if err != nil {
			panic(fmt.Sprint(err))
		}
		elapsed := time.Since(started).Nanoseconds()
		usage := reply["usage"].(map[string]int64)
		if usage["input_tokens"] != 39 || usage["output_tokens"] != 3 {
			panic("invalid token total")
		}
		if i >= 0 {
			samples = append(samples, elapsed)
		}
	}
	f, err := os.Create(*output)
	if err != nil {
		panic(err)
	}
	g := gzip.NewWriter(f)
	if err := json.NewEncoder(g).Encode(map[string]any{"arm": "go", "samples_ns": samples}); err != nil {
		panic(err)
	}
	if err := g.Close(); err != nil {
		panic(err)
	}
	if err := f.Close(); err != nil {
		panic(err)
	}
}
