// Package protocols describes the native inference surfaces served by a local lane.
package protocols

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
)

const Responses = "v1/responses"
const Messages = "v1/messages"

func Native(path string) bool { return path == Responses || path == Messages }

func StatefulReference(p map[string]any) string {
	for _, name := range []string{"previous_response_id", "conversation"} {
		if p[name] != nil {
			return name
		}
	}
	items, _ := p["input"].([]any)
	for _, raw := range items {
		if item, ok := raw.(map[string]any); ok && item["type"] == "item_reference" {
			return "input item of type item_reference"
		}
	}
	return ""
}
func StatelessError(field string) string {
	return fmt.Sprintf("'%s' is not supported: Logos does not keep conversation state at the provider. Send the full conversation in 'input' instead.", field)
}

var billingMarker = regexp.MustCompile(`(?i)^x-anthropic-billing-header:[ \t]*(?:[\p{L}\p{N}_.-]+=[^;\n]*;[ \t]*)+`)

// PrepareLocal preserves the native payload, including tools, images and provider extensions.
func PrepareLocal(path string, p map[string]any) {
	if path == Messages {
		switch sys := p["system"].(type) {
		case string:
			trimmed := billingMarker.ReplaceAllString(sys, "")
			if trimmed != sys {
				if trimmed == "" {
					delete(p, "system")
				} else {
					p["system"] = trimmed
				}
			}
		case []any:
			if len(sys) == 0 {
				break
			}
			first, _ := sys[0].(map[string]any)
			text, _ := first["text"].(string)
			clean := billingMarker.ReplaceAllString(text, "")
			if clean != text {
				if clean != "" {
					first["text"] = clean
				} else if len(sys) > 1 {
					p["system"] = sys[1:]
				} else {
					delete(p, "system")
				}
			}
		}
	}
	if stream, _ := p["stream"].(bool); stream && (path == "v1/chat/completions" || path == "v1/completions") {
		p["stream_options"] = map[string]any{"include_usage": true}
	}
}

type Event struct {
	GeneratedCharacters int64
	ProvisionalUsage    bool
	Usage               map[string]json.RawMessage
	Tier                string
	Text                string
	Content             bool
	Terminal            bool
	Failed              bool
	Final               json.RawMessage
}

type eventObject struct {
	Type     string                     `json:"type"`
	Usage    map[string]json.RawMessage `json:"usage"`
	Tier     json.RawMessage            `json:"service_tier"`
	Error    json.RawMessage            `json:"error"`
	Delta    json.RawMessage            `json:"delta"`
	Response json.RawMessage            `json:"response"`
	Message  json.RawMessage            `json:"message"`
	Block    json.RawMessage            `json:"content_block"`
}

func FailureEvent(name string) bool {
	return name == "response.failed" || name == "response.error" || name == "error"
}

// Inspect reads only local accounting metadata. The caller forwards the original bytes.
func Inspect(path, name string, raw []byte) (Event, error) {
	var e eventObject
	if err := json.Unmarshal(raw, &e); err != nil {
		return Event{}, err
	}
	kind := e.Type
	if kind == "" {
		kind = name
	}
	hasError := len(e.Error) > 0 && string(e.Error) != "null" && string(e.Error) != "{}" && string(e.Error) != `""`
	out := Event{
		Usage:  e.Usage,
		Tier:   billingcounts.ServiceTier(e.Tier),
		Failed: FailureEvent(name) || FailureEvent(kind) || hasError,
	}
	out.Terminal = out.Failed
	if path == Responses {
		if kind == "response.completed" || kind == "response.incomplete" || kind == "response.failed" {
			out.Terminal = true
			out.Final = e.Response
		}
		if err := out.readResponse(e.Response); err != nil {
			return Event{}, err
		}
		if strings.HasSuffix(kind, ".delta") {
			var delta string
			if json.Unmarshal(e.Delta, &delta) == nil {
				out.GeneratedCharacters = int64(utf8.RuneCountInString(delta))
				out.Content = delta != ""
				if kind == "response.output_text.delta" {
					out.Text = delta
				}
			}
		}
	} else if path == Messages {
		// message_start advertises a placeholder output count.
		out.ProvisionalUsage = kind != "message_delta"
		switch kind {
		case "message_start":
			var message eventObject
			if len(e.Message) > 0 {
				if err := json.Unmarshal(e.Message, &message); err != nil {
					return Event{}, err
				}
			}
			out.Usage = message.Usage
		case "content_block_start":
			var block struct {
				Type     string
				Name     string
				Text     string
				Thinking string
			}
			if json.Unmarshal(e.Block, &block) == nil {
				out.Content = block.Text != "" || block.Thinking != "" || block.Name != ""
			}
		case "content_block_delta":
			var delta struct {
				Text     string
				Thinking string
				Partial  string `json:"partial_json"`
			}
			if json.Unmarshal(e.Delta, &delta) == nil {
				out.GeneratedCharacters = int64(utf8.RuneCountInString(delta.Text) + utf8.RuneCountInString(delta.Thinking) + utf8.RuneCountInString(delta.Partial))
				out.Text = delta.Text
				out.Content = delta.Text != "" || delta.Thinking != "" || delta.Partial != ""
			}
		case "message_stop":
			out.Terminal = true
		}
	}
	return out, nil
}

// A stream can name the tier at creation and report usage only at completion.
// Before the terminal event, ignore placeholder counts and unrelated fields.
func (out *Event) readResponse(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var tier json.RawMessage
	if out.Terminal {
		var response eventObject
		if err := json.Unmarshal(raw, &response); err != nil {
			return err
		}
		if response.Usage != nil {
			out.Usage = response.Usage
		}
		tier = response.Tier
	} else {
		var metadata struct {
			Tier json.RawMessage `json:"service_tier"`
		}
		if json.Unmarshal(raw, &metadata) != nil {
			return nil
		}
		tier = metadata.Tier
	}
	if value := billingcounts.ServiceTier(tier); value != "" {
		out.Tier = value
	}
	return nil
}
