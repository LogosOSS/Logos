package worker

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestStreamErrorDetails(t *testing.T) {
	const body = `{"error":{"message":"rate limited"}}`
	err := streamResult(&Frame{Type: "stream_end", StatusCode: 429, Error: "busy", Body: json.RawMessage(body)})
	var failure *StreamError
	if !errors.As(err, &failure) || failure.Status != 429 || string(failure.Body) != body || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("lost failure details: %#v", err)
	}
}
