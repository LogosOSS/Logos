package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

func prefixedID(id, prefix string) string {
	if strings.HasPrefix(id, prefix) {
		return id
	}
	if prefix == "chatcmpl-" {
		id = strings.TrimPrefix(id, "msg_")
	}
	if id == "" {
		var raw [12]byte
		_, _ = rand.Read(raw[:])
		id = hex.EncodeToString(raw[:])
	}
	return prefix + id
}
func messageUsage(u document) document {
	in := number(u["prompt_tokens"])
	if u["prompt_tokens"] == nil {
		in = number(u["input_tokens"])
	}
	out := number(u["completion_tokens"])
	if u["completion_tokens"] == nil {
		out = number(u["output_tokens"])
	}
	cached := number(obj(u["prompt_tokens_details"])["cached_tokens"]) + number(obj(u["input_tokens_details"])["cached_tokens"])
	result := document{"input_tokens": in, "output_tokens": out, "cache_creation_input_tokens": 0, "cache_read_input_tokens": cached}
	copyParams(result, u, "cost", "cost_currency")
	return result
}
func completionUsage(u document) document {
	cached := number(u["cache_read_input_tokens"])
	in := number(u["input_tokens"]) + number(u["cache_creation_input_tokens"]) + cached
	out := number(u["output_tokens"])
	result := document{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out}
	if cached > 0 {
		result["prompt_tokens_details"] = document{"cached_tokens": cached}
	}
	copyParams(result, u, "cost", "cost_currency")
	return result
}
func endReason(reason string, tool bool) string {
	switch reason {
	case "length", "max_output_tokens", "max_tokens", "model_context_window_exceeded":
		return "max_tokens"
	case "tool_calls", "function_call", "tool_use":
		return "tool_use"
	case "content_filter", "refusal":
		return "refusal"
	}
	if tool {
		return "tool_use"
	}
	return "end_turn"
}
func chatReason(reason string, tool bool) string {
	switch endReason(reason, tool) {
	case "max_tokens":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}
func translated(d string) bool { return d == fromChat || d == fromResponses || d == fromMessages }
func translateReply(d deployment, m document) document {
	if m == nil {
		return nil
	}
	if m["error"] != nil {
		e := obj(m["error"])
		msg := firstText(e["message"], m["error"], "Upstream provider error")
		if d.dialect == fromMessages {
			return document{"error": document{"message": msg, "type": firstText(e["type"], "api_error")}}
		}
		return document{"type": "error", "error": document{"type": firstText(e["type"], "api_error"), "message": msg}}
	}
	model := firstText(m["model"], d.name)
	if d.dialect == fromMessages {
		var texts []string
		var calls []any
		for _, v := range arr(m["content"]) {
			b := obj(v)
			switch str(b["type"]) {
			case "text":
				texts = append(texts, str(b["text"]))
			case "tool_result":
				if text := plain(b["content"], "\n"); text != "" {
					texts = append(texts, text)
				}
			case "tool_use":
				calls = append(calls, document{"id": b["id"], "type": "function", "function": document{"name": b["name"], "arguments": formattedArguments(b["input"])}})
			}
		}
		msg := document{"role": "assistant", "content": strings.Join(texts, ""), "refusal": nil}
		if len(texts) == 0 {
			msg["content"] = nil
		}
		if len(calls) > 0 {
			msg["tool_calls"] = calls
		}
		choice := document{"index": 0, "message": msg, "logprobs": nil, "finish_reason": chatReason(str(m["stop_reason"]), len(calls) > 0)}
		return document{"id": prefixedID(str(m["id"]), "chatcmpl-"), "model": model, "object": "chat.completion", "created": time.Now().Unix(), "choices": []any{choice}, "usage": completionUsage(obj(m["usage"]))}
	}
	content := []any{}
	reason := ""
	tool := false
	if d.dialect == fromResponses {
		for _, raw := range arr(m["output"]) {
			b := obj(raw)
			switch str(b["type"]) {
			case "message":
				for _, p := range arr(b["content"]) {
					part := obj(p)
					if s := firstText(part["text"], part["refusal"]); s != "" {
						content = append(content, textPart(s))
					}
				}
			case "function_call":
				content = append(content, document{"type": "tool_use", "id": firstText(b["call_id"], b["id"]), "name": b["name"], "input": arguments(b["arguments"])})
				tool = true
			}
		}
		if m["status"] == "incomplete" {
			reason = "length"
		}
	} else if choices := arr(m["choices"]); len(choices) > 0 {
		choice := obj(choices[0])
		msg := obj(choice["message"])
		txt := firstText(plain(msg["content"], ""), msg["refusal"])
		if txt != "" {
			content = append(content, textPart(txt))
		}
		for _, raw := range arr(msg["tool_calls"]) {
			c := obj(raw)
			f := obj(c["function"])
			content = append(content, document{"type": "tool_use", "id": c["id"], "name": f["name"], "input": arguments(f["arguments"])})
			tool = true
		}
		reason = str(choice["finish_reason"])
	}
	return document{"id": prefixedID(str(m["id"]), "msg_"), "model": model, "role": "assistant", "type": "message", "content": content, "stop_reason": endReason(reason, tool), "stop_sequence": nil, "usage": messageUsage(obj(m["usage"]))}
}
func translatedBody(d deployment, raw []byte) []byte {
	if !translated(d.dialect) {
		return raw
	}
	body := translateReply(d, decodeDoc(raw))
	if body == nil {
		return raw
	}
	result, err := json.Marshal(body)
	if err != nil {
		return raw
	}
	return result
}

// An upstream may return an argument string directly; preserve its original bytes.
// Object arguments are encoded in the same format as the Messages compatibility API.
func formattedArguments(value any) string {
	if raw, ok := value.(string); ok {
		return raw
	}
	if value == nil {
		value = document{}
	}
	raw := compactValue(value)
	var out strings.Builder
	quoted, escaped := false, false
	for _, r := range raw {
		out.WriteRune(r)
		if escaped {
			escaped = false
			continue
		}
		if quoted && r == '\\' {
			escaped = true
			continue
		}
		if r == '"' {
			quoted = !quoted
		}
		if !quoted && (r == ',' || r == ':') {
			out.WriteByte(' ')
		}
	}
	return out.String()
}
