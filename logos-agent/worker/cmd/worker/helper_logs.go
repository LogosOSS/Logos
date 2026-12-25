package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type helperReport struct {
	code   int
	output string
}

func (e *engine) helperOutput(ctx context.Context, cid string, count int, environment map[string]string) string {
	q := url.Values{"tail": {strconv.Itoa(count)}, "stdout": {"true"}, "stderr": {"true"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker/v1.45/containers/"+url.PathEscape(cid)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return "(helper output was unavailable)"
	}
	res, err := e.http.Do(req)
	if err != nil {
		return "(helper output was unavailable)"
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return fmt.Sprintf("(helper output returned HTTP %d)", res.StatusCode)
	}
	text, err := helperTail(res.Body, count)
	if err != nil {
		return "(helper output could not be decoded)"
	}
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		if value := environment[k]; value != "" {
			text = strings.ReplaceAll(text, value, "***")
		}
	}
	return text
}

func helperTail(src io.Reader, count int) (string, error) {
	const capBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(src, capBytes+1))
	if err != nil || len(data) > capBytes {
		return "", errors.New("helper output exceeds the limit")
	}
	var stream bytes.Buffer
	for len(data) > 0 {
		if len(data) < 8 || (data[0] != 1 && data[0] != 2) {
			return "", errors.New("invalid Docker log frame")
		}
		length := int64(binary.BigEndian.Uint32(data[4:8]))
		if length > int64(len(data)-8) {
			return "", io.ErrUnexpectedEOF
		}
		stream.Write(data[8 : 8+length])
		data = data[8+length:]
	}
	var lines []string
	for l := range strings.SplitSeq(stream.String(), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, boundedText(l, 200))
		}
	}
	return strings.Join(lines[max(0, len(lines)-count):], " / "), nil
}
