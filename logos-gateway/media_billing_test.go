package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"logos.local/gateway/billingcounts"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWhisperDispatchUsesRequestedOrResolvedModel(t *testing.T) {
	for _, tc := range []struct{ op, requested, resolved, format, want string }{
		{"audio/transcriptions", "alias", "Whisper-1", "", "json"},
		{"audio/translations", "my-whisper", "alias", "SRT", "srt"},
		{"audio/transcriptions", "whisper-1", "", "verbose_json", ""},
		{"audio/transcriptions", "whisper-1", "", "other", ""},
		{"audio/transcriptions", "gpt-transcribe", "", "text", ""},
		{"chat/completions", "whisper-1", "", "json", ""},
	} {
		f := object{}
		f["model"], _ = json.Marshal(tc.requested)
		f["response_format"], _ = json.Marshal(tc.format)
		req := httptest.NewRequest("POST", "/v1/"+tc.op, nil)
		d := deployment{name: tc.resolved}
		b, _ := json.Marshal(f)
		raw, err := cloudRequest(req, tc.op, f, b, &d)
		if err != nil || d.transcriptFormat != tc.want {
			t.Fatalf("%+v: %s, %v", tc, d.transcriptFormat, err)
		}
		if tc.want != "" && jsonText(parseObject(raw)["response_format"]) != "verbose_json" {
			t.Errorf("provider format: %s", raw)
		}
	}
}

func TestSubtitleRenderingAndInvalidVerboseResponses(t *testing.T) {
	raw := []byte(`{"text":"a b","segments":[{"start":"0.0015","end":1,"text":" a "},{"start":1,"end":3600.01,"text":"b"}]}`)
	b, ct, err := billingcounts.RenderTranscript(raw, "srt")
	want := "1\n00:00:00,002 --> 00:00:01,000\na\n\n2\n00:00:01,000 --> 01:00:00,010\nb\n"
	if err != nil || ct != "application/x-subrip" || string(b) != want {
		t.Fatal(string(b), ct, err)
	}
	for _, v := range []string{`null`, `{}`, `{"text":"a"}`, `{"text":"a","segments":[{}]}`, `{"text":"a","segments":[{"start":0,"end":1e19}]}`} {
		if _, _, err := billingcounts.RenderTranscript([]byte(v), "vtt"); err == nil {
			t.Errorf("invalid subtitle accepted: %s", v)
		}
	}
	for format, want := range map[string]string{"json": `{"text":"é"}`, "text": "é", "vtt": "WEBVTT\n\n\n"} {
		b, _, err := billingcounts.RenderTranscript([]byte(`{"text":"é","segments":[]}`), format)
		if err != nil || string(b) != want {
			t.Errorf("%s: %s, %v", format, b, err)
		}
	}
}

func TestImageQuantitiesUseDeliveredImagesAndKeepReportedZeros(t *testing.T) {
	b := &imageBilling{direct: true, modelName: "gpt-image-1.5", size: "64x32"}
	body := objectOf([]byte(`{"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens_details":{"cached_image_tokens":0,"cached_text_tokens":2}},"output_tokens":5},"data":[{},{"url":"image"},{"b64_json":"A","size":"64x64"}]}`))
	got := b.observe(body).main
	if got["billed_output_images"] != 2 || got["billed_output_pixels"] != 6144 || got["completion_image_tokens"] != 5 || got["prompt_tokens"] != 8 {
		t.Fatal(got)
	}
	if n, ok := got["prompt_cache_read_image_tokens"]; !ok || n != 0 || got["prompt_cache_read_text_tokens"] != 2 {
		t.Fatal(got)
	}
	if empty := b.observe(object{}).main; len(empty) != 1 || empty["image_generation_request"] != 1 {
		t.Fatal(empty)
	}
}

func TestImageResponseForwardsLargeResultsAndPricesOnlyTheNestedUsage(t *testing.T) {
	original := strings.Repeat("x", jsonCaptureLimit+2048)
	extra := strings.Repeat("q", 4096)
	doc := `{"type":"response.completed","response":{"usage":{"input_tokens":515,"vendor":"` + extra + `"},"output":[{"type":"image_generation_call","result":"` + original + `"}],"tool_usage":{"image_gen":{"input_tokens":57,"output_tokens":458,"output_tokens_details":{"image_tokens":272}}}}}`
	var w bytes.Buffer
	out := bufio.NewWriter(&w)
	c := capture{}
	request := imageBilling{toolModel: 23, size: "2x3"}
	s := imageEventFrame{out: out, price: func(raw []byte) json.RawMessage {
		o := objectOf(bytes.TrimSpace(raw))
		if o["response"] != nil {
			return nil
		}
		got := request.observe(o)
		if got == nil || got.main["prompt_tokens"] != 515 || got.tool["prompt_tokens"] != 57 || got.tool["completion_image_tokens"] != 272 || got.tool["billed_output_pixels"] != 6 || got.model != 23 {
			t.Fatalf("tool usage: %v document=%s", got, raw[:min(600, len(raw))])
		}
		return json.RawMessage("0.4")
	}}
	input := "event: response.completed\r\ndata: " + strings.Replace(doc, `"vendor":`, "\r\ndata: "+`"vendor":`, 1) + "\r\n\r\ndata: [DONE]\n\n"
	for _, b := range []byte(input) {
		s.put(b, &c)
	}
	if err := out.Flush(); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(w.String(), "\n") {
		if data, ok := strings.CutPrefix(line, "data:"); ok && strings.TrimSpace(data) != "[DONE]" {
			lines = append(lines, data)
		}
	}
	nested := objectOf(objectOf(bytes.TrimSpace([]byte(strings.Join(lines, "\n"))))["response"])
	reported := objectOf(nested["usage"])
	if !c.terminal || string(reported["cost"]) != "0.4" || textOf(reported["vendor"]) != extra || textOf(objectOf(arrayOf(nested["output"])[0])["result"]) != original {
		t.Fatal("stream payload or cost differs")
	}
}

func TestOfferingAnUnusedImageToolKeepsTheChatUsage(t *testing.T) {
	d := deployment{images: &imageBilling{toolModel: 23}}
	c := capture{image: &imageUsage{model: 23, tool: usage{}}}
	raw := []byte(`{"usage":{"input_tokens":5},"tool_usage":{"image_gen":{"input_tokens":0,"output_tokens":0}},"output":[{"type":"message"}]}`)
	g := Gateway{}
	g.observe(t.Context(), d, &c, raw, &timing{}, time.Now())
	if c.image != nil || c.counts["prompt_tokens"] != 5 {
		t.Fatal(c)
	}
}

func TestBatchImagesMatchTheRequestByCustomID(t *testing.T) {
	meta := batchRequestMetadata(objectOf([]byte(`{"url":"/v1/responses","body":{"model":"chat","tools":[{"type":"image_generation","model":"image","size":"2x3"}]}}`)))
	raw := []byte(`{"custom_id":"test","response":{"status_code":200,"body":{"usage":{"input_tokens":2},"output":[{"type":"image_generation_call","result":"A"}],"tool_usage":{"image_gen":{"input_tokens":4,"output_tokens_details":{"image_tokens":2}}}}}}`)
	got, ok := batchOutputLine(raw, 1, 1, batchModels{primary: map[string]int{"chat": 1}, image: map[string]int{"image": 2}}, map[string]batchRequestUsage{"test": meta})
	if !ok || got.Model != 1 || got.ImageModel != 2 || got.Counts["prompt_tokens"] != 2 || got.Tool["prompt_tokens"] != 4 || got.Tool["billed_output_pixels"] != 6 {
		t.Fatal(got)
	}
}
