package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

func whisperFormat(op string, fields object, resolved string) string {
	if (op != "audio/transcriptions" && op != "audio/translations") || bodyStream(fields) {
		return ""
	}
	if !strings.Contains(strings.ToLower(resolved), "whisper") && !strings.Contains(strings.ToLower(textOf(fields["model"])), "whisper") {
		return ""
	}
	format := strings.ToLower(textOf(fields["response_format"]))
	switch format {
	case "":
		return "json"
	case "json", "text", "srt", "vtt":
		return format
	default:
		return ""
	}
}

func subtitleTime(n json.Number, sep byte) (string, error) {
	sec, err := n.Float64()
	ms := math.RoundToEven(math.Max(0, sec) * 1000)
	if err != nil || math.IsNaN(ms) || ms >= float64(math.MaxInt64) {
		return "", errors.New("invalid subtitle timestamp")
	}
	t := int64(ms)
	return fmt.Sprintf("%02d:%02d:%02d%c%03d", t/3600000, t/60000%60, t/1000%60, sep, t%1000), nil
}

func renderTranscript(raw []byte, format string) ([]byte, string, error) {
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
