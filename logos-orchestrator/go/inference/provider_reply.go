package inference

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/protocols"
)

type laneReply struct {
	Perf            map[string]monitoring.Span `json:"perf"`
	Status          int                        `json:"status_code"`
	Headers         map[string]string          `json:"headers"`
	Body            json.RawMessage            `json:"body"`
	Encoding        *string                    `json:"body_encoding"`
	Base64          *string                    `json:"body_base64"`
	upstreamStatus  int
	upstreamMessage string
}

// Keep the worker's original status for settlement. The public protocol
// can remap an upstream 500 to a client error for context overflow.
func (r *laneReply) normalizeFailure() {
	r.upstreamStatus = r.Status
	r.Status, r.Body, r.upstreamMessage = providerFailure(r.Status, r.Body)
}

func (r laneReply) failure() (string, string) {
	status := "error"
	if r.upstreamStatus == http.StatusGatewayTimeout {
		status = "timeout"
	}
	reason := fmt.Sprintf("logosnode infer returned HTTP %d", r.upstreamStatus)
	if r.upstreamMessage != "" {
		reason += ": " + r.upstreamMessage
	}
	return status, reason
}

// Only the message belongs in the request log. Other fields can include
// request data even when the caller disabled payload logging.
func upstreamMessage(body any) string {
	if object, ok := body.(map[string]any); ok {
		body = object["error"]
		if nested, ok := body.(map[string]any); ok {
			body = nested["message"]
		}
	}
	text, _ := body.(string)
	text = strings.TrimSpace(text)
	if len(text) > 500 {
		runes := []rune(text)
		if len(runes) > 500 {
			return string(runes[:497]) + "..."
		}
	}
	return text
}

func errorBody(raw []byte) any {
	var body any
	if len(raw) > 0 && json.Unmarshal(raw, &body) != nil {
		return string(raw)
	}
	return body
}

func providerFailure(status int, raw []byte) (int, []byte, string) {
	body := errorBody(raw)
	status, out := protocols.NormalizeError(status, body)
	data, _ := json.Marshal(out)
	return status, data, upstreamMessage(body)
}

func (r *laneReply) writeResponse(w http.ResponseWriter) {
	// An explicit provider message is a terminal event even when it arrives
	// before the first keepalive. Worker failures without one keep their HTTP
	// status until the client has received a stream.
	if stream, ok := w.(*keepaliveWriter); ok && r.upstreamMessage != "" {
		stream.writeProviderError(r.Body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(r.Status)
	_, _ = w.Write(r.Body)
}
