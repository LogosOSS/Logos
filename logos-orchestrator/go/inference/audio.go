package inference

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"mime"
	"strings"

	"logos.local/gateway/billingcounts"
	"logos.local/orchestrator/monitoring"
)

type laneReply struct {
	Perf     map[string]monitoring.Span `json:"perf"`
	Status   int                        `json:"status_code"`
	Headers  map[string]string          `json:"headers"`
	Body     json.RawMessage            `json:"body"`
	Encoding *string                    `json:"body_encoding"`
	Base64   *string                    `json:"body_base64"`
}

// Preserve the upstream representation on HTTP. Local jobs get a JSON value
// so their poll result can carry binary data without changing its encoding.
func (v laneReply) audio(tr *tracking, format string, job bool) ([]byte, string, error) {
	ct := v.Headers["content-type"]
	if _, _, err := mime.ParseMediaType(ct); err != nil {
		ct = "application/octet-stream"
	}
	var data []byte
	var err error
	var asJSON bool
	switch {
	case v.Encoding != nil || v.Base64 != nil:
		if v.Encoding == nil || *v.Encoding != "base64" || v.Base64 == nil {
			return nil, "", errors.New("invalid encoded worker reply")
		}
		data, err = base64.StdEncoding.Strict().DecodeString(*v.Base64)
		if err == nil && tr.full {
			tr.response, _ = json.Marshal(map[string]any{"binary_response": true, "content_type": ct, "size": len(data)})
		}
	case len(v.Body) > 0 && v.Body[0] == '"':
		var str string
		err = json.Unmarshal(v.Body, &str)
		data = []byte(str)
		if tr.full {
			tr.response = v.Body
		}
	default:
		asJSON = true
		ct = "application/json"
		data = v.Body
		var fields map[string]json.RawMessage
		if e := json.Unmarshal(v.Body, &fields); e != nil {
			return nil, "", e
		}
		var usage map[string]json.RawMessage
		if raw := fields["usage"]; len(raw) > 0 {
			_ = json.Unmarshal(raw, &usage)
		}
		if e := tr.event(v.Body); e != nil {
			return nil, "", e
		}
		tr.counts = billingcounts.Audio(fields, usage, tr.counts)
		if tr.full {
			tr.response = v.Body
		}
		if format != "" {
			data, ct, err = billingcounts.RenderTranscript(v.Body, format)
			asJSON = format == "json"
		}
	}
	if err != nil {
		return nil, "", err
	}
	if job && !asJSON {
		if strings.HasPrefix(ct, "text/") || ct == "application/x-subrip" || format != "" {
			data, err = json.Marshal(string(data))
		} else {
			data, err = json.Marshal(map[string]any{"content_base64": base64.StdEncoding.EncodeToString(data), "content_type": ct, "encoding": "base64"})
		}
		ct = "application/json"
	}
	return data, ct, err
}
