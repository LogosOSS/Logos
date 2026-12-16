package protocols

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
)

// ReadBody keeps file contents out of the audit representation even with full logging.
func ReadBody(w http.ResponseWriter, r *http.Request, path string) (map[string]any, json.RawMessage, *Upload, *BodyError) {
	if AudioUpload(path) {
		u, f := ReadUpload(w, r)
		if f != nil {
			return nil, nil, nil, f
		}
		return u.Fields(), u.AuditJSON(), u, nil
	}
	b, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 50<<20))
	if e != nil {
		return nil, nil, nil, &BodyError{413, "Request exceeds size limit"}
	}
	var p map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if d.Decode(&p) != nil || p == nil || d.Decode(new(any)) != io.EOF {
		return nil, nil, nil, &BodyError{400, "Invalid inference request"}
	}
	if _, ok := p["_logos_multipart"]; ok {
		return nil, nil, nil, &BodyError{400, "Invalid multipart inference request"}
	}
	return p, b, nil, nil
}

// ForwardBody serializes the canonical model for both the JSON and multipart transports.
func ForwardBody(r *http.Request, p map[string]any, u *Upload, model string, nonStreaming bool) error {
	p["model"] = model
	if u != nil {
		u.Set("model", model)
		if nonStreaming && p["stream"] != nil {
			u.Set("stream", "false")
		}
		return u.HTTP(r)
	}
	if nonStreaming {
		p["stream"] = false
		delete(p, "stream_options")
	}
	raw, e := json.Marshal(p)
	if e != nil {
		return e
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	r.GetBody = nil
	return nil
}
