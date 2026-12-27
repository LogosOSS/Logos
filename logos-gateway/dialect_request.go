package main

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

func imageURL(src document) string {
	switch str(src["type"]) {
	case "url":
		return str(src["url"])
	case "base64":
		return "data:" + str(src["media_type"]) + ";base64," + str(src["data"])
	}
	return ""
}
func imageSource(address string) document {
	if payload, found := strings.CutPrefix(address, "data:"); found {
		mime, data, ok := strings.Cut(payload, ";base64,")
		if !ok {
			return nil
		}
		return document{"type": "base64", "media_type": mime, "data": data}
	}
	if strings.HasPrefix(address, "https://") || strings.HasPrefix(address, "http://") {
		return document{"type": "url", "url": address}
	}
	return nil
}
func arguments(v any) document {
	if m := obj(v); m != nil {
		return m
	}
	raw := strings.TrimSpace(str(v))
	if raw == "" {
		return document{}
	}
	var value any
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	if d.Decode(&value) != nil {
		return document{"_raw": raw}
	}
	if m := obj(value); m != nil {
		return m
	}
	return document{"_raw": value}
}
func textPart(text string) document { return document{"type": "text", "text": text} }
func defaultSchema(v any) any {
	if obj(v) != nil {
		return v
	}
	return document{"type": "object", "properties": document{}}
}
func toMessages(m document) document {
	out := document{"model": m["model"], "max_tokens": 20000}
	copyParams(out, m, "stream", "top_p", "max_tokens")
	renameParam(out, m, "max_tokens", "max_completion_tokens")
	if t, ok := m["temperature"].(json.Number); ok {
		f, e := t.Float64()
		if e == nil {
			out["temperature"] = max(0, min(1, f))
		}
	}
	if s := str(m["stop"]); s != "" {
		out["stop_sequences"] = []string{s}
	} else if l := arr(m["stop"]); len(l) > 0 {
		out["stop_sequences"] = l
	}
	turns := []document{}
	var system []string
	for _, item := range arr(m["messages"]) {
		msg := obj(item)
		role := firstText(msg["role"], "user")
		if role == "system" || role == "developer" {
			if s := plain(msg["content"], "\n"); s != "" {
				system = append(system, s)
			}
			continue
		}
		var blocks []any
		if role == "tool" || role == "function" {
			role = "user"
			blocks = append(blocks, document{"type": "tool_result", "tool_use_id": firstText(msg["tool_call_id"], msg["name"]), "content": plain(msg["content"], "\n")})
		} else {
			for _, part := range parts(msg["content"]) {
				b := obj(part)
				switch str(b["type"]) {
				case "text", "input_text", "output_text":
					if s := str(b["text"]); s != "" {
						blocks = append(blocks, textPart(s))
					}
				case "image_url":
					if src := imageSource(firstText(obj(b["image_url"])["url"], b["image_url"])); src != nil {
						blocks = append(blocks, document{"type": "image", "source": src})
					}
				}
			}
			if role == "assistant" {
				for _, call := range arr(msg["tool_calls"]) {
					c := obj(call)
					f := obj(c["function"])
					blocks = append(blocks, document{"type": "tool_use", "id": c["id"], "name": f["name"], "input": arguments(f["arguments"])})
				}
				if fn := obj(msg["function_call"]); fn != nil {
					blocks = append(blocks, document{"type": "tool_use", "id": firstText(fn["name"], "tool_call"), "name": fn["name"], "input": arguments(fn["arguments"])})
				}
			}
		}
		if len(blocks) == 0 {
			continue
		}
		if n := len(turns); n > 0 && turns[n-1]["role"] == role {
			turns[n-1]["content"] = append(arr(turns[n-1]["content"]), blocks...)
		} else {
			turns = append(turns, document{"role": role, "content": blocks})
		}
	}
	out["messages"] = turns
	if len(system) > 0 {
		out["system"] = strings.Join(system, "\n")
	}
	var tools []document
	for _, raw := range arr(m["tools"]) {
		fn := obj(obj(raw)["function"])
		if name := str(fn["name"]); name != "" {
			tools = append(tools, document{"name": name, "description": str(fn["description"]), "input_schema": defaultSchema(fn["parameters"])})
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
		choice := document{}
		switch str(m["tool_choice"]) {
		case "required":
			choice["type"] = "any"
		case "auto", "none":
			choice["type"] = m["tool_choice"]
		}
		if f := obj(obj(m["tool_choice"])["function"]); f != nil {
			choice = document{"type": "tool", "name": f["name"]}
		}
		if m["parallel_tool_calls"] == false {
			if len(choice) == 0 {
				choice["type"] = "auto"
			}
			choice["disable_parallel_tool_use"] = true
		}
		if len(choice) > 0 {
			out["tool_choice"] = choice
		}
	}
	return out
}

var reasoningModel = regexp.MustCompile(`(?i)(?:^|[/_.-])(?:o[134](?:[-_.]|$)|gpt[-_.]?5(?:[-_.]|$))`)

func fromMessageRequest(m document, responses bool, model string, endpoint *url.URL) document {
	reason := reasoningModel.MatchString(model)
	out := document{"model": m["model"]}
	copyParams(out, m, "stream")
	sys := []string{}
	if s := plain(m["system"], "\n\n"); s != "" {
		sys = append(sys, s)
	}
	turns := []any{}
	for _, raw := range arr(m["messages"]) {
		msg := obj(raw)
		role := firstText(msg["role"], "user")
		if role == "system" || role == "developer" {
			if s := plain(msg["content"], "\n\n"); s != "" {
				sys = append(sys, s)
			}
			continue
		}
		var body, calls, results []any
		for _, p := range parts(msg["content"]) {
			b := obj(p)
			switch str(b["type"]) {
			case "text", "document":
				s := str(b["text"])
				if b["type"] == "document" {
					src := obj(b["source"])
					if src["type"] != "text" {
						continue
					}
					s = str(src["data"])
				}
				typ := "text"
				if responses {
					typ = "input_text"
					if role == "assistant" {
						typ = "output_text"
					}
				}
				body = append(body, document{"type": typ, "text": s})
			case "image":
				if address := imageURL(obj(b["source"])); address != "" {
					if responses {
						body = append(body, document{"type": "input_image", "image_url": address})
					} else {
						body = append(body, document{"type": "image_url", "image_url": document{"url": address}})
					}
				}
			case "tool_result":
				output := plain(b["content"], "\n")
				if responses {
					results = append(results, document{"type": "function_call_output", "call_id": b["tool_use_id"], "output": output})
				} else {
					results = append(results, document{"role": "tool", "tool_call_id": b["tool_use_id"], "content": output})
				}
			case "tool_use":
				fn := document{"name": b["name"], "arguments": formattedArguments(b["input"])}
				if responses {
					fn["type"] = "function_call"
					fn["call_id"] = b["id"]
					calls = append(calls, fn)
				} else {
					calls = append(calls, document{"id": b["id"], "type": "function", "function": fn})
				}
			}
		}
		turns = append(turns, results...)
		if responses {
			if len(body) > 0 {
				turns = append(turns, document{"type": "message", "role": role, "content": body})
			}
			turns = append(turns, calls...)
		} else if len(body) > 0 || role == "assistant" {
			turn := document{"role": role, "content": body}
			onlyText := true
			for _, p := range body {
				if obj(p)["type"] != "text" {
					onlyText = false
				}
			}
			if onlyText {
				turn["content"] = plain(body, "\n")
			}
			if len(calls) > 0 {
				turn["tool_calls"] = calls
			}
			turns = append(turns, turn)
		}
	}
	system := strings.Join(sys, "\n\n")
	if responses {
		out["input"] = turns
		if system != "" {
			out["instructions"] = system
		}
		renameParam(out, m, "max_output_tokens", "max_tokens")
		out["store"] = false
	} else {
		if system != "" {
			role := "system"
			if reason {
				role = "developer"
			}
			turns = append([]any{document{"role": role, "content": system}}, turns...)
		}
		out["messages"] = turns
		key := "max_completion_tokens"
		version := endpoint.Query().Get("api-version")
		if (strings.HasSuffix(endpoint.Path, "/completions") && !strings.HasSuffix(endpoint.Path, "/chat/completions")) || len(version) >= 10 && version[:10] < "2024-09-01" {
			key = "max_tokens"
		}
		renameParam(out, m, key, "max_tokens")
		if !reason {
			copyParams(out, m, "temperature", "top_p")
			renameParam(out, m, "stop", "stop_sequences")
		}
		if m["stream"] == true {
			out["stream_options"] = document{"include_usage": true}
		}
	}
	effort := str(obj(m["output_config"])["effort"])
	if effort == "" && obj(m["thinking"])["type"] == "enabled" {
		effort = "medium"
	}
	if effort != "" {
		if responses {
			out["reasoning"] = document{"effort": effort}
		} else if reason {
			out["reasoning_effort"] = effort
		}
	}
	var tools []document
	for _, raw := range arr(m["tools"]) {
		b := obj(raw)
		if name := str(b["name"]); name != "" && b["input_schema"] != nil {
			fn := document{"name": name, "description": str(b["description"]), "parameters": defaultSchema(b["input_schema"])}
			if responses {
				fn["type"] = "function"
				tools = append(tools, fn)
			} else {
				tools = append(tools, document{"type": "function", "function": fn})
			}
		}
	}
	if len(tools) > 0 {
		out["tools"] = tools
		c := obj(m["tool_choice"])
		switch str(c["type"]) {
		case "auto", "none":
			out["tool_choice"] = c["type"]
		case "any":
			out["tool_choice"] = "required"
		case "tool":
			if responses {
				out["tool_choice"] = document{"type": "function", "name": c["name"]}
			} else {
				out["tool_choice"] = document{"type": "function", "function": document{"name": c["name"]}}
			}
		}
		if c["disable_parallel_tool_use"] == true {
			out["parallel_tool_calls"] = false
		}
	}
	return out
}
