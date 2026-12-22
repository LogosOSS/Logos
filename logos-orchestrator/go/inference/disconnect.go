package inference

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/identity"
)

// Only use this before sending a response. A committed keepalive stream
// translates the error into its existing event format.
func replyIfCanceled(w http.ResponseWriter, r *http.Request) bool {
	if r.Context().Err() != context.Canceled {
		return false
	}
	identity.PublicError(w, 499, "Client closed request")
	return true
}

// The socket can reject a response before net/http cancels the request.
// A worker may independently return context.Canceled or a transport error.
var errClientWrite = errors.New("client stream write failed")

func clientClosed(ctx context.Context, transferErr error) bool {
	return errors.Is(transferErr, errClientWrite) ||
		ctx.Err() == context.Canceled && errors.Is(transferErr, context.Canceled)
}

// The request failed, but the client consumed GPU work. Never synthesize
// usage for a failed provider, an idle timeout or a completed stream.
func (t *tracking) clientDisconnect(ctx context.Context, transferErr error, payload map[string]any) bool {
	if t.failed || t.terminal || !clientClosed(ctx, transferErr) {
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
