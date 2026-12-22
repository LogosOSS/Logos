package inference

import (
	"context"
	"encoding/json"
	"errors"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
)

// The request failed, but the client consumed GPU work. Never synthesize
// usage for a failed provider, an idle timeout or a completed stream.
func (t *tracking) clientDisconnect(ctx context.Context, transferErr error, payload map[string]any) bool {
	if t.failed || t.terminal || ctx.Err() != context.Canceled || !errors.Is(transferErr, context.Canceled) {
		return false
	}
	if !t.settledUsage {
		prompt := int64(promptEstimate(payload))
		if prompt == 0 && len(payload) > 0 {
			if raw, err := json.Marshal(payload); err == nil {
				prompt = (int64(utf8.RuneCount(raw)) + 3) / 4
			}
		}
		completion := (t.generatedCharacters + 3) / 4
		t.counts = billingcounts.Counts{"prompt_tokens": prompt, "completion_tokens": completion, "total_tokens": prompt + completion, "usage_estimated": 1}
	}
	if t.full {
		t.response, _ = json.Marshal(map[string]any{"content": t.text.String(), "truncated": t.truncated, "usage": t.counts})
	}
	t.disconnected = true
	return true
}

func toolCharacters(tools []json.RawMessage) int64 {
	var total int64
	for _, raw := range tools {
		var tool struct{ Function struct{ Arguments string } }
		if json.Unmarshal(raw, &tool) == nil {
			total += int64(utf8.RuneCountInString(tool.Function.Arguments))
		}
	}
	return total
}
