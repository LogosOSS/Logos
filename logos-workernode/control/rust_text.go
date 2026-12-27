package main

import (
	"errors"
	"slices"
)

// validateRustText checks the inputs consumed by the two text-generation
// routes. Properties described in function and output schemas are user text.
func validateRustText(path string, payload map[string]any) error {
	if path != "v1/chat/completions" && path != "v1/completions" {
		return errors.New("this Rust text lane accepts /v1/chat/completions and /v1/completions")
	}
	if _, ok := payload["_logos_multipart"]; ok {
		return errors.New("this Rust text lane accepts JSON text requests")
	}
	if hasPromptObject(payload["prompt"]) {
		return errors.New("this Rust text lane accepts text or token ID prompts")
	}
	if raw := payload["modalities"]; raw != nil {
		modes, ok := raw.([]any)
		if !ok || len(modes) != 1 || modes[0] != "text" {
			return errors.New("this Rust text lane accepts only the text modality")
		}
	}
	if raw := payload["tools"]; raw != nil {
		tools, ok := raw.([]any)
		if !ok {
			return errors.New("tools must be a list of function tools")
		}
		for _, tool := range tools {
			if stringField(object(tool), "type") != "function" {
				return errors.New("this Rust text lane accepts function tools")
			}
		}
	}
	if raw := payload["messages"]; raw != nil {
		messages, ok := raw.([]any)
		if !ok {
			return errors.New("messages must be a list")
		}
		for _, msg := range messages {
			message, ok := msg.(map[string]any)
			if !ok || !textChatContent(message["content"]) {
				return errors.New("this Rust text lane accepts only text chat content")
			}
		}
	}
	for key, child := range payload {
		switch key {
		case "tools", "functions", "response_format", "structured_outputs":
			continue
		}
		if rustMediaInput(key, child) {
			return errors.New("this Rust text lane does not accept media inputs")
		}
	}
	return nil
}

func hasPromptObject(value any) bool {
	switch prompt := value.(type) {
	case map[string]any:
		return true
	case []any:
		return slices.ContainsFunc(prompt, hasPromptObject)
	}
	return false
}

func textChatContent(content any) bool {
	switch value := content.(type) {
	case nil, string:
		return true
	case []any:
		for _, raw := range value {
			part := object(raw)
			if _, ok := part["text"].(string); !ok || stringField(part, "type") != "text" {
				return false
			}
		}
		return true
	}
	return false
}

func rustMediaInput(key string, value any) bool {
	if mediaField(key) {
		return true
	}
	switch key {
	case "multi_modal_data", "prompt_embeds", "image_embeds", "mm_processor_kwargs", "media_io_kwargs":
		return true
	}
	switch child := value.(type) {
	case map[string]any:
		if mediaField(stringField(child, "type")) {
			return true
		}
		for k, v := range child {
			if rustMediaInput(k, v) {
				return true
			}
		}
	case []any:
		for _, part := range child {
			if rustMediaInput("", part) {
				return true
			}
		}
	}
	return false
}
