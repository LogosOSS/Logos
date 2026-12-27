package inference

import (
	"logos.local/gateway/modelnames"
	"strings"
)

func checkImageTools(payload map[string]any, grants []deployment) *fault {
	tools, _ := payload["tools"].([]any)
	var first string
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		if tool["type"] != "image_generation" {
			continue
		}
		name, _ := tool["model"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			name = "gpt-image-1"
		}
		if first != "" && !strings.EqualFold(first, name) {
			return &fault{403, "A request may use one image model in its image_generation tools."}
		}
		first = name
	}
	if first != "" && len(modelnames.Resolve(grants, first)) == 0 {
		return &fault{403, "The image_generation tool uses an image model this key may not use."}
	}
	return nil
}

func hasServerWebSearch(payload map[string]any) bool {
	tools, _ := payload["tools"].([]any)
	for _, raw := range tools {
		t, _ := raw.(map[string]any)
		kind, _ := t["type"].(string)
		if strings.HasPrefix(kind, "web_search_") {
			return true
		}
	}
	return false
}
