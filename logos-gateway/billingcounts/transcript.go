package billingcounts

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func subtitleTime(n json.Number, sep byte) (string, error) {
	sec, err := n.Float64()
	ms := math.RoundToEven(math.Max(0, sec) * 1000)
	if err != nil || math.IsNaN(ms) || ms >= float64(math.MaxInt64) {
		return "", errors.New("invalid subtitle timestamp")
	}
	t := int64(ms)
	return fmt.Sprintf("%02d:%02d:%02d%c%03d", t/3600000, t/60000%60, t/1000%60, sep, t%1000), nil
}

func RenderTranscript(raw []byte, format string) ([]byte, string, error) {
	var reply struct {
		Text     *string
		Segments *[]struct {
			Start, End json.Number
			Text       string
		}
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Text == nil {
		return nil, "", errors.New("missing transcription text")
	}
	switch format {
	case "json":
		b, err := json.Marshal(struct {
			Text string `json:"text"`
		}{*reply.Text})
		return b, "application/json", err
	case "text":
		return []byte(*reply.Text), "text/plain; charset=utf-8", nil
	}
	if reply.Segments == nil {
		return nil, "", errors.New("missing subtitle segments")
	}
	var out bytes.Buffer
	sep := byte(',')
	media := "application/x-subrip"
	if format == "vtt" {
		out.WriteString("WEBVTT\n\n")
		sep = '.'
		media = "text/vtt; charset=utf-8"
	}
	for i, segment := range *reply.Segments {
		start, err := subtitleTime(segment.Start, sep)
		if err != nil {
			return nil, "", err
		}
		end, err := subtitleTime(segment.End, sep)
		if err != nil {
			return nil, "", err
		}
		if i > 0 {
			out.WriteString("\n\n")
		}
		if format == "srt" {
			fmt.Fprintf(&out, "%d\n", i+1)
		}
		fmt.Fprintf(&out, "%s --> %s\n%s", start, end, strings.TrimSpace(segment.Text))
	}
	out.WriteByte('\n')
	return out.Bytes(), media, nil
}

func WhisperFormat(op, requested, resolved, format string, stream bool) string {
	if stream || (op != "audio/transcriptions" && op != "audio/translations") {
		return ""
	}
	if !strings.Contains(strings.ToLower(requested), "whisper") && !strings.Contains(strings.ToLower(resolved), "whisper") {
		return ""
	}
	switch f := strings.ToLower(format); f {
	case "":
		return "json"
	case "json", "text", "srt", "vtt":
		return f
	}
	return ""
}

// Audio endpoints may report fractional seconds as a usage quantity or a
// top-level duration. Prefer explicit usage over verbose response metadata.
func Audio(root, reported map[string]json.RawMessage, counts Counts) Counts {
	raw := reported["seconds"]
	if len(reported) == 0 {
		raw = root["duration"]
	}
	value := string(raw)
	if len(raw) > 0 && raw[0] == '"' {
		if json.Unmarshal(raw, &value) != nil {
			return counts
		}
		value = strings.TrimSpace(value)
	}
	seconds, err := strconv.ParseFloat(value, 64)
	ms := math.Ceil(seconds * 1000)
	if err != nil || math.IsNaN(ms) || ms < 0 || ms >= float64(math.MaxInt64) {
		return counts
	}
	if counts == nil {
		counts = Counts{}
	}
	delete(counts, "seconds")
	counts["audio_milliseconds"] = int64(ms)
	return counts
}
