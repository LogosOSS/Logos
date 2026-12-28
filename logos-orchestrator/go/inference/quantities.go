package inference

import (
	"encoding/json"
	"unicode/utf8"

	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/protocols"
)

// Count delivered text without counting roles, tool definitions or attachments.
func textCharacters(content any) int64 {
	if text, ok := content.(string); ok {
		return int64(utf8.RuneCountInString(text))
	}
	parts, _ := content.([]any)
	var n int64
	for _, part := range parts {
		if item, ok := part.(map[string]any); ok {
			if text, ok := item["text"].(string); ok {
				part = text
			} else {
				part = item["content"]
			}
		}
		n += textCharacters(part)
	}
	return n
}

func nativeCharacters(raw []byte) int64 {
	var response struct {
		Content any `json:"content"`
		Output  []struct {
			Content any `json:"content"`
		} `json:"output"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return 0
	}
	if response.Output == nil {
		return textCharacters(response.Content)
	}
	var n int64
	for _, item := range response.Output {
		n += textCharacters(item.Content)
	}
	return n
}

func (t *tracking) reply(raw []byte) error {
	if err := t.event(raw); err != nil {
		return err
	}
	if protocols.Native(t.path) {
		t.outputCharacters = nativeCharacters(raw)
	}
	return nil
}

func (t *tracking) addQuantities(request map[string]any) {
	if t.counts == nil {
		t.counts = billingcounts.Counts{}
	}
	t.counts["billed_requests"] = 1
	input := textCharacters(request["input"]) + textCharacters(request["prompt"])
	messages, _ := request["messages"].([]any)
	for _, raw := range messages {
		message, _ := raw.(map[string]any)
		input += textCharacters(message["content"])
	}
	if input > 0 {
		t.counts["billed_input_characters"] = input
	}
	if t.outputCharacters > 0 {
		t.counts["billed_output_characters"] = t.outputCharacters
	}
}
