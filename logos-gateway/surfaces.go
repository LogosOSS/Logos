package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

func publicMethod(m string) bool {
	switch m {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return true
	}
	return false
}
func inferencePath(path string) bool {
	for _, prefix := range []string{"/v1", "/v2", "/openai", "/jobs"} {
		if path == prefix || strings.HasPrefix(path, prefix+"/") {
			return true
		}
	}
	return nativePath(path)
}
func cleanPath(path string) bool {
	lower := strings.ToLower(path)
	for _, s := range []string{"//", "\\", ";", "/./", "/../", "%2e", "%2f", "%5c", "%25", "%3b", "%00", "%0a", "%0d"} {
		if strings.Contains(lower, s) {
			return false
		}
	}
	return !strings.HasSuffix(path, "/.") && !strings.HasSuffix(path, "/..")
}
func normalizedPath(path string) string {
	if path != "/openai" && !strings.HasPrefix(path, "/openai/") {
		return path
	}
	r := strings.TrimPrefix(path, "/openai")
	if r == "" || r == "/" {
		return "/v1"
	}
	if r == "/v1" || r == "/v2" || strings.HasPrefix(r, "/v1/") || strings.HasPrefix(r, "/v2/") {
		return r
	}
	return "/v1" + r
}
func cloudOperation(path, method string) string {
	if method != http.MethodPost {
		return ""
	}
	n := normalizedPath(path)
	if nativePath(n) || n == "/v2/embed" || n == "/v2/rerank" {
		return n
	}
	r, ok := strings.CutPrefix(n, "/v1/")
	if !ok {
		return ""
	}
	switch r {
	case "chat/completions", "messages", "messages/count_tokens", "rerank", "score", "systemone", "completions", "embeddings", "responses", "images/generations", "images/edits", "images/variations", "audio/speech", "audio/transcriptions", "audio/translations":
		return r
	}
	return ""
}
func listingOrWarmup(path, method string) bool {
	n := normalizedPath(path)
	if method == http.MethodGet {
		return n == "/v1/models" || n == "/v1/model/info" || strings.HasPrefix(n, "/v1/models/")
	}
	return method == http.MethodPost && strings.HasPrefix(n, "/v1/models/") && strings.HasSuffix(n, "/warmup") && len(n) > len("/v1/models//warmup")
}
func nativePath(path string) bool {
	switch path {
	case "/pooling", "/score", "/rerank", "/classify", "/tokenize", "/detokenize":
		return true
	}
	return false
}

func orchestratorModel(name string) bool {
	return strings.HasPrefix(strings.ToLower(name), "logos-v")
}

type object = map[string]json.RawMessage

func parseObject(raw []byte) object {
	var fields object
	if json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	return fields
}

func jsonText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	if raw[0] == '"' {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	if raw[0] == '{' || raw[0] == '[' || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	return string(raw)
}

func statefulReference(fields object) string {
	for _, f := range []string{"previous_response_id", "conversation"} {
		if v := fields[f]; len(v) > 0 && !bytes.Equal(v, []byte("null")) {
			return "'" + f + "'"
		}
	}
	var items []struct{ Type string }
	if v := fields["input"]; len(v) > 0 && v[0] == '[' {
		// Other entries may be strings or scalars. A type mismatch must not suppress a reference elsewhere.
		_ = json.Unmarshal(v, &items)
		for _, item := range items {
			if item.Type == "item_reference" {
				return "An input item of type 'item_reference'"
			}
		}
	}
	return ""
}

func reasoningEffort(fields object) string {
	for _, path := range [][]string{{"reasoning_effort"}, {"reasoning", "effort"}, {"output_config", "effort"}, {"chat_template_kwargs", "reasoning_effort"}} {
		raw := fields[path[0]]
		if len(path) > 1 {
			raw = parseObject(raw)[path[1]]
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if s = strings.TrimSpace(s); s != "" {
				return strings.ToLower(s)
			}
		}
	}
	return ""
}

func bodyStream(fields object) bool {
	// Jackson asBoolean(false) accepts a boolean, "true", and nonzero numeric values.
	v := fields["stream"]
	if len(v) == 0 {
		return false
	}
	if v[0] == '"' {
		return strings.TrimSpace(jsonText(v)) == "true"
	}
	if bytes.Equal(v, []byte("true")) {
		return true
	}
	var n float64
	return json.Unmarshal(v, &n) == nil && n != 0
}

func providerBody(fields object, body []byte, d deployment) ([]byte, error) {
	path := strings.TrimRight(strings.SplitN(d.target, "?", 2)[0], "/")
	include := (strings.HasSuffix(path, "/chat/completions") || strings.HasSuffix(path, "/completions")) && bodyStream(fields)
	if !include && d.azureModel == "" {
		return body, nil
	}
	if include {
		opts := object{}
		if raw := fields["stream_options"]; len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
			if err := json.Unmarshal(raw, &opts); err != nil {
				return nil, err
			}
		}
		opts["include_usage"] = json.RawMessage("true")
		fields["stream_options"], _ = json.Marshal(opts)
	}
	if d.azureModel != "" {
		fields["model"], _ = json.Marshal(d.azureModel)
	}
	return json.Marshal(fields)
}
