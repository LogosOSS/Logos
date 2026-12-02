package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"reflect"
	"testing"
)

func TestCloudOperationMeteringPreservesNonTokenDimensions(t *testing.T) {
	fields := parseObject([]byte(`{"input":[{"type":"input_image","size":"2x3"},{"type":"input_video","duration_seconds":16}],"prompt":"ä","messages":[{"content":[{"type":"input_image","width":5,"height":3},{"text":"two"}]}],"document_annotation_format":"json","tools":[{"type":"web_search","search_context_size":"high"},{"type":"maps"}]}`))
	m := newOperationMeter("rerank", fields)
	m.observe(parseObject([]byte(`{"choices":[{"message":{"content":"hi"}}],"output":[{"type":"web_search_call","action":{"queries":["A","B"]}}],"pages":[{},{}],"candidates":[{"groundingMetadata":{"webSearchQueries":["Q"]}}],"usage":{"contentPolicyUnits":3}}`)), false, "")
	got := usage{}
	m.addTo(got)
	want := usage{"billed_requests": 1, "billed_input_characters": 4, "billed_input_images": 2, "billed_input_pixels": 21, "billed_input_video_milliseconds": 16000, "billed_input_video_milliseconds_above_8s": 16000, "billed_input_video_milliseconds_above_15s": 16000, "billed_search_queries_high": 2, "billed_search_prompts_high": 1, "billed_annotation_pages": 2, "billed_ocr_pages": 2, "billed_google_maps_queries": 1, "billed_guardrail_contentPolicyUnits": 3, "billed_output_characters": 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCloudOperationMeteringTracksCompletedMediaAndStreamingText(t *testing.T) {
	m := newOperationMeter("audio/speech", parseObject([]byte(`{"duration":"2.004","resolution":"1080p"}`)))
	if m.counts["billed_output_milliseconds_1080p"] != 2004 {
		t.Fatal(m.counts)
	}
	m.observe(parseObject([]byte(`{"duration":4.3}`)), false, "")
	if m.counts["billed_output_milliseconds_1080p"] != 4300 {
		t.Fatal(m.counts)
	}
	m = newOperationMeter("messages", nil)
	m.observe(parseObject([]byte(`{"choices":[{"delta":{"content":"hé"}}]}`)), true, "")
	m.observe(parseObject([]byte(`{"choices":[{"delta":{"content":"y"}}]}`)), true, "")
	m.observe(parseObject([]byte(`{"delta":{"text":"!"}}`)), true, "content_block_delta")
	if m.counts["billed_output_characters"] != 4 {
		t.Fatal(m.counts)
	}
	gifBytes := []byte{'G', 'I', 'F', '8', '9', 'a', 6, 0, 9, 0, 0, 0, 0}
	data, _ := json.Marshal(map[string]string{"data": base64.StdEncoding.EncodeToString(gifBytes)})
	if got := mediaPixels(object{"source": data}); got != 54 {
		t.Fatal(got)
	}
	if got := mediaPixels(parseObject([]byte(`{"image_url":{"url":"https://synthetic.example/image.png"}}`))); got != 0 {
		t.Fatal(got)
	}
}

func TestQueuedAndMixedCloudDeploymentsKeepSchedulerTariffs(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/completions", nil)
	policy := namedPolicy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", cost: -1024}
	cloud := deployment{model: 1, provider: 2, kind: "cloud", privacy: policy.privacy}
	d, denied := chooseNamed([]deployment{cloud, {model: 1, provider: 3, kind: "logosnode", privacy: "LOCAL"}}, policy, "2", "completions")
	if denied != nil || !meteredOperation("completions", r, d) {
		t.Fatalf("missing mixed-deployment tariff: %v", denied)
	}
	for _, key := range []any{cloudJobKey{}, batchPriorityKey{}} {
		if !meteredOperation("completions", r.WithContext(context.WithValue(r.Context(), key, true)), cloud) {
			t.Error("missing queued tariff")
		}
	}
	if meteredOperation("completions", r, cloud) {
		t.Error("changed direct JSON tariff")
	}
	for _, header := range []string{"policy", "logos-context", "logos_context"} {
		for _, value := range []string{"", "contract"} {
			r.Header.Set(header, value)
			if !meteredOperation("completions", r, cloud) {
				t.Errorf("missing scheduler tariff for %s=%q", header, value)
			}
			r.Header.Del(header)
		}
	}
}
