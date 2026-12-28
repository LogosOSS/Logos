package inference

import "strings"

// prompts mirrors the chat and Responses payloads consumed by the classifier.
// The last user and system/developer messages supply the ranking text.
func prompts(p map[string]any) (user, system string) {
	messages, _ := p["messages"].([]any)
	if len(messages) == 0 {
		system, _ = p["instructions"].(string)
		if input, ok := p["input"].(string); ok {
			return input, system
		}
		messages, _ = p["input"].([]any)
	}
	for _, raw := range messages {
		m, _ := raw.(map[string]any)
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		if parts, ok := m["content"].([]any); ok {
			var texts []string
			for _, part := range parts {
				block, _ := part.(map[string]any)
				if block["type"] == "text" || block["type"] == "input_text" {
					text, _ := block["text"].(string)
					texts = append(texts, text)
				}
			}
			content = strings.Join(texts, " ")
		}
		switch strings.ToLower(role) {
		case "user":
			user = content
		case "system", "developer":
			system = content
		}
	}
	return user, system
}
