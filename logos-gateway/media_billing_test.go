package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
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
	b, ct, err := renderTranscript(raw, "srt")
	want := "1\n00:00:00,002 --> 00:00:01,000\na\n\n2\n00:00:01,000 --> 01:00:00,010\nb\n"
	if err != nil || ct != "application/x-subrip" || string(b) != want {
		t.Fatal(string(b), ct, err)
	}
	for _, v := range []string{`null`, `{}`, `{"text":"a"}`, `{"text":"a","segments":[{}]}`, `{"text":"a","segments":[{"start":0,"end":1e19}]}`} {
		if _, _, err := renderTranscript([]byte(v), "vtt"); err == nil {
			t.Errorf("invalid subtitle accepted: %s", v)
		}
	}
	for format, want := range map[string]string{"json": `{"text":"é"}`, "text": "é", "vtt": "WEBVTT\n\n\n"} {
		b, _, err := renderTranscript([]byte(`{"text":"é","segments":[]}`), format)
		if err != nil || string(b) != want {
			t.Errorf("%s: %s, %v", format, b, err)
		}
	}
}

func TestImageQuantitiesUseReturnedCountAndPreserveReportedTokens(t *testing.T) {
	g := Gateway{}
	d := deployment{images: imageRequestBilling("images/generations", parseObject([]byte(`{"size":"64 X 32","n":3,"prompt":"é界"}`)))}
	for _, tc := range []struct {
		raw           string
		count, pixels int64
	}{
		{`{"data":[{},{}],"usage":{"input_tokens":8}}`, 2, 4096},
		{`{"data":[],"usage":{"input_tokens":8}}`, 0, 0},
		{`{"usage":{"input_tokens":8}}`, 3, 6144},
	} {
		var c capture
		g.observe(t.Context(), d, &c, []byte(tc.raw), &timing{}, time.Now())
		if c.counts["prompt_tokens"] != 8 || c.counts["billed_requests"] != 1 || c.counts["billed_input_characters"] != 2 ||
			c.counts["billed_output_images"] != tc.count || c.counts["billed_output_pixels"] != tc.pixels {
			t.Errorf("%v", c.counts)
		}
	}
	bill := imageRequestBilling("images/edits", parseObject([]byte(`{"size":"2147483647x2147483647","n":-3}`)))
	if u := bill.quantities(nil, -1); u["billed_output_images"] != 1 || u["billed_output_pixels"] != 0 {
		t.Fatal(u)
	}
}

func TestLargeImageRelayPreservesBytesAndProviderUsage(t *testing.T) {
	bill := &imageBilling{requested: 3, pixels: 5}
	img := strings.Repeat("x", jsonCaptureLimit)
	body := `{"created":10,"data":[{"b64_json":"` + img + `"},{"url":"file"}],"usage":{"output_tokens":4},"service_tier":"DEFAULT"}`
	var c capture
	var w bytes.Buffer
	if err := relayLargeImage(&w, strings.NewReader(body), bill, &c); err != nil || w.String() != body || c.tier != "default" ||
		c.counts["billed_output_pixels"] != 10 || c.counts["completion_tokens"] != 4 {
		t.Fatal(err, c)
	}
	for _, raw := range []string{`{"data":null}`, `{}`, `{"data":[]}`} {
		c = capture{}
		if err := relayLargeImage(io.Discard, strings.NewReader(raw), bill, &c); err != nil || c.counts["billed_requests"] != 1 {
			t.Error(raw, c, err)
		}
	}
	for _, raw := range []string{`[]`, `{"error":{"detail":"bad"}}`, `{"data":1}`, `{"data":[1]}`, `{"usage":[`, `{`, `{"data":[`} {
		c = capture{}
		w.Reset()
		if err := relayLargeImage(&w, strings.NewReader(raw), bill, &c); err != nil || w.String() != raw || len(c.counts) > 0 {
			t.Error(raw, c, err)
		}
	}
	failure := errors.New("source interrupted")
	err := relayLargeImage(io.Discard, io.MultiReader(strings.NewReader(`{"data":[`), failingImageRead{failure}), bill, &c)
	if !errors.Is(err, failure) {
		t.Fatalf("missing transport failure: %v", err)
	}
}

type failingImageRead struct{ err error }

func (r failingImageRead) Read([]byte) (int, error) { return 0, r.err }
