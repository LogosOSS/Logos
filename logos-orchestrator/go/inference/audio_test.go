package inference

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLocalAudioUsesOneMeteredResultForSubtitlesAndJob(t *testing.T) {
	r := laneReply{Status: 200, Body: json.RawMessage(`{"duration":2.0505,"text":"Wort","segments":[{"start":0,"end":2,"text":"Wort"}]}`)}
	tr := tracking{full: true, path: "v1/audio/transcriptions"}
	raw, ct, err := r.audio(&tr, "srt", false)
	if err != nil || ct != "application/x-subrip" || string(raw) != "1\n00:00:00,000 --> 00:00:02,000\nWort\n" || tr.counts["audio_milliseconds"] != 2051 {
		t.Fatal(ct, string(raw), tr.counts, err)
	}
	raw, ct, err = r.audio(&tr, "text", true)
	if err != nil || ct != "application/json" || string(raw) != `"Wort"` {
		t.Fatal(ct, string(raw), err)
	}
	enc, b := "base64", "/wAA"
	r = laneReply{Body: json.RawMessage("null"), Encoding: &enc, Base64: &b, Headers: map[string]string{"content-type": "audio/wav"}}
	raw, ct, err = r.audio(&tr, "", false)
	if err != nil || ct != "audio/wav" || len(raw) != 3 || raw[0] != 255 || strings.Contains(string(tr.response), "/wAA") {
		t.Fatal(ct, raw, string(tr.response), err)
	}
	raw, _, err = r.audio(&tr, "", true)
	if err != nil || !strings.Contains(string(raw), `"encoding":"base64"`) {
		t.Fatal(string(raw), err)
	}
	b = "bad base64"
	if _, _, err = r.audio(&tr, "", false); err == nil {
		t.Fatal("corrupt binary data treated as success")
	}
}
