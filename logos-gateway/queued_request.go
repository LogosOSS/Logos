package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type batchPriorityKey struct{}

const batchPriorityHeader = "X-Logos-Internal-Batch-Priority"

func batchPrioritySignature(secret string, keyID int) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("batch-low:" + strconv.Itoa(keyID)))
	return hex.EncodeToString(mac.Sum(nil))
}

type queuedResponse struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	exceeded bool
}

func (w *queuedResponse) Header() http.Header { return w.header }
func (w *queuedResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *queuedResponse) Write(b []byte) (int, error) {
	w.WriteHeader(200)
	if len(b) > limit-w.body.Len() {
		w.exceeded = true
		return 0, errors.New("job response exceeds storage limit")
	}
	return w.body.Write(b)
}
func (w *queuedResponse) Flush() {}

func (g *Gateway) executeQueued(ctx context.Context, keyID int, path string, headers http.Header, body []byte) (status int, out []byte, h http.Header) {
	// The HTTP handler normally contains an interrupted relay; asynchronous workers
	// have no net/http recovery boundary of their own.
	defer func() {
		if cause := recover(); cause != nil {
			log.Printf("queued relay interrupted: %T", cause)
			status, out, h = 502, []byte(`{"detail":"Upstream response interrupted"}`), nil
		}
	}()
	// Without a client that waits, a held request waits as long as its own deadline allows.
	if !g.deploy.waitForRelease(ctx, 0) {
		return 503, []byte(`{"detail":"Gateway unavailable"}`), nil
	}
	defer g.deploy.arrived()()
	// Keep waiting for the asynchronous submission's own HTTP slot to be released,
	// including when the process is configured for a single concurrent request.
	for !g.tryAcquire() {
		select {
		case <-ctx.Done():
			return 503, []byte(`{"detail":"Gateway unavailable"}`), nil
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer g.release()
	var credential string
	err := g.db.QueryRowContext(ctx, `SELECT key_value FROM api_keys WHERE id=$1 AND is_active AND internal_service IS NULL`, keyID).Scan(&credential)
	if errors.Is(err, sql.ErrNoRows) {
		return 401, []byte(`{"detail":"Inactive API key"}`), nil
	}
	if err != nil {
		return 503, []byte(`{"detail":"Gateway database unavailable"}`), nil
	}
	k, policy, err := g.admission.auth(ctx, credential)
	if errors.Is(err, sql.ErrNoRows) {
		return 401, []byte(`{"detail":"Inactive API key"}`), nil
	}
	if err != nil || k.id != keyID {
		return 503, []byte(`{"detail":"Could not authorize job"}`), nil
	}
	header := headers.Clone()
	if header == nil {
		header = make(http.Header)
	}
	for _, n := range []string{"Authorization", "X-Api-Key", "logos-key", "logos_key"} {
		header.Del(n)
	}
	header.Set("Authorization", "Bearer "+credential)
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	if strings.HasPrefix(strings.ToLower(header.Get("Content-Type")), "multipart/") {
		fields, err := inferenceFields(cloudOperation(path, http.MethodPost), header.Get("Content-Type"), body)
		if err != nil {
			return 400, []byte(`{"detail":"Invalid multipart request"}`), nil
		}
		if _, ok := fields["stream"]; ok {
			body, err = rewriteMultipartFields(header.Get("Content-Type"), body, map[string]string{"stream": "false"})
			if err != nil {
				return 400, []byte(`{"detail":"Invalid stream field"}`), nil
			}
		}
	} else if fields := parseObject(body); fields != nil && (fields["stream"] != nil || fields["stream_options"] != nil) {
		fields["stream"] = json.RawMessage("false")
		delete(fields, "stream_options")
		body, _ = json.Marshal(fields)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	if err != nil || !strings.HasPrefix(path, "/") || !cleanPath(req.URL.EscapedPath()) || cloudOperation(req.URL.EscapedPath(), req.Method) == "" {
		return 400, []byte(`{"detail":"Invalid job endpoint"}`), nil
	}
	if ctx.Value(cloudJobKey{}) == nil {
		req = req.WithContext(context.WithValue(ctx, batchPriorityKey{}, k.id))
	}
	req.Header = header
	k.level = effectiveLogLevel(header, k.level)
	resp := &queuedResponse{header: make(http.Header)}
	g.serveModel(resp, req, k, policy, body, time.Now())
	if resp.exceeded {
		return 502, []byte(`{"detail":"Job response exceeds storage limit"}`), nil
	}
	if resp.status == 0 {
		resp.status = 200
	}
	return resp.status, resp.body.Bytes(), resp.header
}
