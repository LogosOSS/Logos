package inference

import (
	"encoding/json"
	"testing"
)

func TestMeteredTranscriptRejectsRawWorkerReply(t *testing.T) {
	enc, data := "base64", "cmF3"
	for _, r := range []laneReply{
		{Status: 200, Body: json.RawMessage(`"raw"`)},
		{Status: 200, Body: json.RawMessage("null"), Encoding: &enc, Base64: &data},
	} {
		tr := tracking{path: "v1/audio/transcriptions"}
		if _, _, err := r.audio(&tr, "text", false); err == nil {
			t.Fatal("unmetered response accepted as a verbose transcript")
		}
		body, _, err := r.audio(&tr, "", false)
		if err != nil || string(body) != "raw" {
			t.Fatalf("unconverted response: %q, %v", body, err)
		}
	}
}
