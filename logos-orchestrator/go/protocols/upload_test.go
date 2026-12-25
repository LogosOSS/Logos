package protocols

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func audioRequest(t *testing.T, fields [][2]string, file []byte) *http.Request {
	t.Helper()
	var b bytes.Buffer
	writer := multipart.NewWriter(&b)
	for _, f := range fields {
		if e := writer.WriteField(f[0], f[1]); e != nil {
			t.Fatal(e)
		}
	}
	p, e := writer.CreateFormFile("file", "clip.wav")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = p.Write(file); e != nil {
		t.Fatal(e)
	}
	if e = writer.Close(); e != nil {
		t.Fatal(e)
	}
	q := httptest.NewRequest("POST", "/v1/audio/transcriptions", &b)
	q.Header.Set("Content-Type", writer.FormDataContentType())
	return q
}
func TestAudioUploadPreservesRepeatedFieldsAndRedactsBytes(t *testing.T) {
	fields := [][2]string{{"model", "alias"}, {"timestamp_granularities[]", "word"}, {"timestamp_granularities[]", "segment"}, {"stream", "yes"}}
	q := audioRequest(t, fields, []byte{0xff, 0x01, 0x02})
	p, audit, u, e := ReadBody(httptest.NewRecorder(), q, "v1/audio/transcriptions")
	if e != nil || p["model"] != "alias" || !u.Stream() {
		t.Fatal(p, e)
	}
	if strings.Contains(string(audit), "content_base64") || strings.Contains(string(audit), "/wEC") || !strings.Contains(string(audit), "clip.wav") {
		t.Fatal(string(audit))
	}
	follow := httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	if err := ForwardBody(follow, p, u, "canonical", true); err != nil {
		t.Fatal(err)
	}
	replay, f := ReadUpload(httptest.NewRecorder(), follow)
	if f != nil || replay.Stream() || replay.Fields()["model"] != "canonical" || !bytes.Equal(replay.file, []byte{0xff, 1, 2}) {
		t.Fatal(replay, f)
	}
	n := 0
	for _, p := range replay.fields {
		if p[0] == "timestamp_granularities[]" {
			n++
		}
	}
	if n != 2 {
		t.Fatal(replay.fields)
	}
}
func TestUploadBoundsAndMarker(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		fields      [][2]string
		want        int
	}{
		{"LOGOS_MAX_AUDIO_UPLOAD_BYTES", "2", [][2]string{{"model", "whisper"}}, 413},
		{"LOGOS_MAX_AUDIO_REQUEST_BYTES", "10", [][2]string{{"model", "whisper"}}, 413},
		{"LOGOS_MAX_AUDIO_FORM_FIELD_BYTES", "2", [][2]string{{"model", "whisper"}}, 400},
		{"LOGOS_MAX_AUDIO_FORM_FIELD_BYTES", "64", [][2]string{{"model", ""}, {"model", "x"}}, 400},
		{"LOGOS_MAX_AUDIO_FORM_FIELD_BYTES", "64", [][2]string{{"model", "x"}, {"model", "y"}}, 400},
		{"LOGOS_MAX_AUDIO_FORM_FIELD_BYTES", "64", [][2]string{{"_logos_multipart", "fake"}}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			q := audioRequest(t, tc.fields, []byte{1, 2, 3})
			q.ContentLength = -1
			_, f := ReadUpload(httptest.NewRecorder(), q)
			if f == nil || f.Code != tc.want {
				t.Fatal(f)
			}
		})
	}
	q := httptest.NewRequest("POST", "/v1/chat/completions", io.NopCloser(strings.NewReader(`{"_logos_multipart":{}}`)))
	if _, _, _, f := ReadBody(httptest.NewRecorder(), q, "v1/chat/completions"); f == nil || f.Code != 400 {
		t.Fatal(f)
	}
}
