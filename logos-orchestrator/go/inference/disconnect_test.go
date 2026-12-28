package inference

import (
	"context"
	"errors"
	"testing"

	"logos.local/orchestrator/protocols"
)

func TestDisconnectedStreamUsesOnlySettledCountsOrGeneratedCharacters(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	prompt := map[string]any{"prompt": "fixture"}
	const placeholder = `{"type":"message_start","message":{"usage":{"input_tokens":42,"output_tokens":1}}}`
	cases := []struct {
		name, path            string
		events                []string
		completion, estimated int64
	}{
		{"tool arguments and reasoning", "v1/chat/completions", []string{`{"choices":[{"delta":{"reasoning_content":"αβγ","tool_calls":[{"function":{"name":"not counted","arguments":"{}"}}]}}]}`}, 2, 1},
		{"native reasoning", protocols.Responses, []string{`{"type":"response.reasoning_text.delta","delta":"12345"}`}, 2, 1},
		{"start placeholder", protocols.Messages, []string{placeholder, `{"type":"content_block_delta","delta":{"thinking":"äβ🤖"}}`, `{"type":"content_block_delta","delta":{"partial_json":"{}"}}`}, 2, 1},
		{"message usage", protocols.Messages, []string{placeholder, `{"type":"message_delta","usage":{"output_tokens":77}}`}, 77, 0},
		{"before first content", protocols.Messages, nil, 0, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stream := tracking{path: tc.path}
			for _, event := range tc.events {
				if err := stream.feed([]byte("data: " + event + "\n\n")); err != nil {
					t.Fatal(err)
				}
			}
			if !stream.clientDisconnect(ctx, context.Canceled, prompt) || stream.counts["completion_tokens"] != tc.completion || stream.counts["usage_estimated"] != tc.estimated || stream.counts["prompt_tokens"] < 1 || stream.response != nil {
				t.Fatalf("settled counts %v, stored payload %v", stream.counts, stream.response != nil)
			}
		})
	}
}

func TestProviderErrorOrCompletedStreamNeverUsesDisconnectEstimate(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, tc := range []struct {
		stream tracking
		err    error
	}{
		{tracking{terminal: true}, context.Canceled},
		{tracking{failed: true}, context.Canceled},
		{tracking{}, context.DeadlineExceeded},
		{tracking{}, errors.New("worker closed")},
		{tracking{}, nil},
	} {
		if tc.stream.clientDisconnect(ctx, tc.err, nil) || tc.stream.counts != nil {
			t.Fatal("estimated usage after terminal event or upstream error", tc.err)
		}
	}
}
