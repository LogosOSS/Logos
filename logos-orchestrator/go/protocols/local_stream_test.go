package protocols

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestLocalJSONStreamFlags(t *testing.T) {
	const path = "v1/chat/completions"
	for _, tc := range []struct {
		value   string
		enabled bool
	}{
		{`true`, true}, {`"true"`, true}, {`" YES "`, true}, {`"on"`, true}, {`"1"`, true}, {`1`, true},
		{`false`, false}, {`"false"`, false}, {`"no"`, false}, {`0`, false}, {`null`, false},
	} {
		for _, allowed := range []bool{false, true} {
			r := httptest.NewRequest("POST", "/"+path, strings.NewReader(`{"stream":`+tc.value+`}`))
			p, _, u, err := ReadBody(httptest.NewRecorder(), r, path)
			if err != nil {
				t.Fatal(err)
			}
			want := allowed && tc.enabled
			got := PrepareLocalStream(p, u, allowed)
			PrepareLocal(path, p)
			_, usage := p["stream_options"]
			if got != want || p["stream"] != want || usage != want {
				t.Errorf("stream=%s allowed=%t: dispatch=%t payload=%v", tc.value, allowed, got, p)
			}
		}
	}
}

func TestLocalMultipartStreamFlags(t *testing.T) {
	const path = "v1/audio/transcriptions"
	for _, tc := range []struct {
		value            string
		allowed, enabled bool
		wantField        string
	}{
		{"on", true, true, "on"}, {"on", false, false, "false"}, {"false", true, false, "false"}, {"", false, false, ""},
	} {
		fields := [][2]string{{"model", "fixture"}}
		if tc.value != "" {
			fields = append(fields, [2]string{"stream", tc.value})
		}
		r := audioRequest(t, fields, []byte("fixture"))
		p, _, u, err := ReadBody(httptest.NewRecorder(), r, path)
		if err != nil {
			t.Fatal(err)
		}
		got := PrepareLocalStream(p, u, tc.allowed)
		field, ok := u.WorkerPayload()["stream"]
		if got != tc.enabled || ok != (tc.wantField != "") || ok && field != tc.wantField {
			t.Errorf("stream=%q allowed=%t: dispatch=%t field=%v", tc.value, tc.allowed, got, field)
		}
	}
}
