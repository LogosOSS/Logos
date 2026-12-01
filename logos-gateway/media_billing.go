package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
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

type imageBilling struct{ requested, pixels, promptChars int64 }

var imageSize = regexp.MustCompile(`([0-9]+)\s*[xX]\s*([0-9]+)`)

func isImageOperation(op string) bool {
	switch op {
	case "images/generations", "images/edits", "images/variations":
		return true
	default:
		return false
	}
}

func imageRequestBilling(op string, fields object) *imageBilling {
	if !isImageOperation(op) {
		return nil
	}
	n, err := strconv.ParseInt(strings.Trim(string(fields["n"]), "\""), 10, 32)
	if err != nil || n < 1 {
		n = 1
	}
	image := &imageBilling{requested: n, promptChars: int64(utf8.RuneCountInString(textOf(fields["prompt"])))}
	if m := imageSize.FindStringSubmatch(textOf(fields["size"])); m != nil {
		w, ew := strconv.ParseInt(m[1], 10, 32)
		h, eh := strconv.ParseInt(m[2], 10, 32)
		if ew == nil && eh == nil {
			image.pixels = w * h
		}
	}
	return image
}

func imageCount(data json.RawMessage) int64 {
	var images []struct{}
	if json.Unmarshal(data, &images) != nil || images == nil {
		return -1
	}
	return int64(len(images))
}

func (b *imageBilling) quantities(u usage, returned int64) usage {
	if u == nil {
		u = usage{}
	}
	if returned < 0 {
		returned = b.requested
	}
	u["billed_requests"] = 1
	if b.promptChars > 0 {
		u["billed_input_characters"] = b.promptChars
	}
	if returned > 0 {
		u["billed_output_images"] = returned
		if b.pixels > 0 && returned <= math.MaxInt32/b.pixels {
			u["billed_output_pixels"] = returned * b.pixels
		}
	}
	return u
}

// Large base64 responses exceed the normal JSON enrichment buffer. Forward the
// original bytes while decoding only one image at a time for settlement.
func relayLargeImage(w io.Writer, src io.Reader, billing *imageBilling, c *capture) error {
	forwarded := &trackedImageRead{Reader: io.TeeReader(src, w)}
	reported, count, tier, ok := imageResponseMetadata(json.NewDecoder(forwarded))
	if ok {
		c.counts = billing.quantities(normalize(reported), count)
		c.tier = strings.ToLower(tier)
	}
	// A parse error must not truncate an otherwise readable provider body.
	if forwarded.err != nil {
		return forwarded.err
	}
	_, err := io.Copy(io.Discard, forwarded)
	return err
}

type trackedImageRead struct {
	io.Reader
	err error
}

func (r *trackedImageRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.err = err
	}
	return n, err
}

func readImageCount(dec *json.Decoder) (int64, error) {
	start, err := dec.Token()
	if err != nil || start == nil {
		return -1, err
	}
	if start != json.Delim('[') {
		return 0, errors.New("invalid image array")
	}
	var count int64
	for dec.More() {
		var image struct{}
		if err := dec.Decode(&image); err != nil {
			return 0, err
		}
		count++
	}
	_, err = dec.Token()
	return count, err
}

func imageResponseMetadata(dec *json.Decoder) (object, int64, string, bool) {
	var reported object
	var tier string
	count := int64(-1)
	if open, err := dec.Token(); err != nil || open != json.Delim('{') {
		return nil, 0, "", false
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, 0, "", false
		}
		switch key {
		case "data":
			count, err = readImageCount(dec)
		case "usage":
			err = dec.Decode(&reported)
		case "service_tier":
			err = dec.Decode(&tier)
		case "error":
			return nil, 0, "", false
		default:
			var discard json.RawMessage
			err = dec.Decode(&discard)
		}
		if err != nil {
			return nil, 0, "", false
		}
	}
	_, err := dec.Token()
	return reported, count, tier, err == nil
}
