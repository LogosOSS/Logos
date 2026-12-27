package main

import (
	"encoding/json"
	"testing"
)

func TestRustTextRequests(t *testing.T) {
	for _, path := range []string{"v1/messages", "v1/responses", "v1/models", "v1/embeddings", "v1/audio/transcriptions", "tokenize", "sleep"} {
		if err := validateRustText(path, nil); err == nil {
			t.Errorf("accepted route %s", path)
		}
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{`{"prompt":"describe file:///example.txt"}`, true},
		{`{"prompt":[[1,2],[3,4]]}`, true},
		{`{"messages":[{"role":"user","content":[{"type":"text","text":"input_image"}]},{"role":"assistant","content":null,"tool_calls":[{"type":"function","function":{"name":"f","arguments":"{\"image_url\":\"text\"}"}}]}],"modalities":["text"]}`, true},
		{`{"response_format":{"type":"json_schema","json_schema":{"schema":{"properties":{"audio":{"type":"string"}}}}}}`, true},
		{`{"tools":[{"type":"function","function":{"parameters":{"properties":{"file":{"type":"object"}}}}}]}`, true},
		{`{"_logos_multipart":{}}`, false},
		{`{"_logos_multipart":null}`, false},
		{`{"modalities":["audio"]}`, false},
		{`{"modalities":["text","audio"]}`, false},
		{`{"messages":[{"content":[{"type":"input_image","image_url":"data:image/png;base64,QQ=="}]}]}`, false},
		{`{"messages":[{"content":[{"type":"image_url","image_url":{"url":"https://media.example/fixture"}}]}]}`, false},
		{`{"messages":[{"content":{"type":"text","text":"x"}}]}`, false},
		{`{"messages":"invalid"}`, false},
		{`{"messages":[{"content":[{"type":"future_modality","data":"x"}]}]}`, false},
		{`{"messages":[{"content":[{"type":"text","text":"x","file_url":"file:///x"}]}]}`, false},
		{`{"prompt":{"prompt_embeds":"data"}}`, false},
		{`{"prompt":[{"unknown_input":"value"}]}`, false},
		{`{"prompt":{"multi_modal_data":{}}}`, false},
		{`{"tools":[{"type":"web_search"}]}`, false},
		{`{"tools":{}}`, false},
		{`{"messages":[null]}`, false},
		{`{"messages":[{"role":"user","content":[{"type":"text","text":12}]}]}`, false},
		{`{"messages":[{"role":"user","content":"generate"}],"media_io_kwargs":{"audio":{}}}`, false},
		{`{"mm_processor_kwargs":{}}`, false},
		{`{"messages":[{"role":"user","content":"ok"}],"prompt_embeds":"encoded"}`, false},
		{`{"other":[{"type":"audio_url"}]}`, false},
		{`{"modalities":"text"}`, false},
		{`{"chat_template_kwargs":{"instructions":"Keep URLs as text"},"messages":[{"role":"assistant","content":null}]}`, true},
	} {
		var payload map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &payload); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"v1/chat/completions", "v1/completions"} {
			if err := validateRustText(path, payload); (err == nil) != tc.want {
				t.Errorf("%s %s: %v", path, tc.raw, err)
			}
		}
	}
}
