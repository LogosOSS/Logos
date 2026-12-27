package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

type inferenceTrace map[string]map[string]int64

func (t inferenceTrace) begin() time.Time {
	if t == nil {
		return time.Time{}
	}
	return time.Now()
}

func (t inferenceTrace) end(phase string, start time.Time) {
	if t != nil {
		t[phase] = map[string]int64{"total_ns": time.Since(start).Nanoseconds(), "count": 1}
	}
}

func tracingEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_WORKER_PERF_TRACE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func inferencePath(lane inferenceLane, p map[string]any) string {
	path := stringField(p, "request_path")
	if path == "" {
		path = lane.InferenceEndpoint
	}
	if path == "" {
		path = "/v1/chat/completions"
	}
	return strings.TrimPrefix(path, "/")
}

func laneURL(lane inferenceLane, p map[string]any) (string, error) {
	path := inferencePath(lane, p)
	switch path {
	case "v1/chat/completions", "v1/completions", "v1/embeddings", "v1/responses", "v1/messages", "v1/audio/transcriptions", "v1/audio/translations", "v1/audio/speech", "v1/models", "v1/systemone", "v1/rerank", "v1/score", "v2/embed", "v2/rerank", "pooling", "score", "rerank", "classify", "tokenize", "detokenize":
	default:
		return "", fmt.Errorf("request path '/%s' is not allowed through the inference proxy", path)
	}
	if lane.Port < 1 || lane.Port > 65535 {
		return "", errors.New("invalid lane port")
	}
	return fmt.Sprintf("http://127.0.0.1:%d/%s", lane.Port, path), nil
}

func (s *workerSession) infer(ctx context.Context, id string, stream bool, p map[string]any) {
	failure := func(err error, code string) {
		if ctx.Err() != nil {
			return
		}
		body := map[string]any{"error": map[string]any{"message": err.Error(), "type": "invalid_request_error", "param": nil, "code": code}}
		if stream {
			end := map[string]any{"type": "stream_end", "cmd_id": id, "success": false, "error": err.Error()}
			if code != "" {
				end["status_code"], end["body"] = 400, body
			}
			_ = s.send(end)
		} else if code != "" {
			s.commandReply(id, map[string]any{"status_code": 400, "body": body, "headers": map[string]string{"content-type": "application/json"}}, nil)
		} else {
			s.commandReply(id, nil, err)
		}
	}
	payload, ok := p["payload"].(map[string]any)
	if p["payload"] == nil {
		payload = map[string]any{}
	} else if !ok {
		failure(errors.New("payload must be an object"), "")
		return
	}
	laneID := strings.TrimSpace(stringField(p, "lane_id"))
	var trace inferenceTrace
	if !stream && s.b.trace {
		trace = inferenceTrace{}
	}
	start := trace.begin()
	lane, err := s.b.engine.Acquire(ctx, laneID)
	trace.end("lane.acquire", start)
	if err != nil {
		failure(err, "")
		return
	}
	release := sync.OnceFunc(func() {
		start := trace.begin()
		if lane.release != nil {
			lane.release()
		} else {
			s.b.engine.Release(laneID)
		}
		trace.end("lane.decrement", start)
	})
	if lane.RustText {
		if _, ok := p["request_path"].(string); !ok && p["request_path"] != nil {
			release()
			failure(errors.New("the inference request path must be a string"), "invalid_request")
			return
		}
		if err := validateRustText(inferencePath(lane, p), payload); err != nil {
			release()
			failure(err, "invalid_request")
			return
		}
	} else {
		domains := s.b.cfg.AllowedMediaDomains
		if provider, ok := s.b.engine.(interface{ AllowedMediaDomains() []string }); ok {
			domains = provider.AllowedMediaDomains()
		}
		if !validateMedia(payload, domains, false, false) {
			release()
			failure(errors.New(mediaPolicyMessage), "invalid_media_url")
			return
		}
	}
	end, result, err := s.relay(ctx, id, stream, lane, p, payload, release, trace)
	// Release before the terminal frame so a following sleep can acquire the
	// lane. This also covers failures before receiving HTTP response headers.
	release()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		failure(err, "")
		return
	}
	if stream {
		_ = s.send(end)
	} else {
		s.commandReply(id, result, nil)
	}
}

func (s *workerSession) relay(ctx context.Context, id string, stream bool, lane inferenceLane, p, payload map[string]any, release func(), trace inferenceTrace) (map[string]any, any, error) {
	startTime := trace.begin()
	target, err := laneURL(lane, p)
	if err != nil {
		return nil, nil, err
	}
	body, contentType, err := laneBody(payload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, body)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", contentType)
	trace.end("relay.prepare", startTime)
	startTime = trace.begin()
	response, err := s.b.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	defer release()
	if stream {
		content := response.Header.Get("Content-Type")
		if content == "" {
			content = "text/event-stream"
		}
		start := map[string]any{"type": "stream_start", "cmd_id": id, "status_code": response.StatusCode, "content_type": content}
		started := false
		if response.StatusCode >= 400 {
			if err = s.send(start); err != nil {
				return nil, nil, err
			}
			started = true
		}
		buf := make([]byte, 32*1024)
		for {
			n, err := response.Body.Read(buf)
			if n > 0 {
				if !started {
					if writeErr := s.send(start); writeErr != nil {
						return nil, nil, writeErr
					}
					started = true
				}
				if writeErr := s.send(map[string]any{"type": "stream_chunk", "cmd_id": id, "chunk_b64": base64.StdEncoding.EncodeToString(buf[:n])}); writeErr != nil {
					return nil, nil, writeErr
				}
			}
			if err != nil {
				if err != io.EOF {
					return nil, nil, err
				}
				break
			}
		}
		if !started {
			return nil, nil, errors.New("lane produced no output")
		}
		if response.StatusCode >= 400 {
			return nil, nil, fmt.Errorf("lane returned HTTP %d", response.StatusCode)
		}
		return map[string]any{"type": "stream_end", "cmd_id": id, "success": true}, nil, nil
	}
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, nil, err
	}
	trace.end("relay.post", startTime)
	release()
	startTime = trace.begin()
	content := response.Header.Get("Content-Type")
	headers := map[string]string{}
	if content != "" {
		headers["content-type"] = content
	}
	out := map[string]any{"status_code": response.StatusCode, "headers": headers, "body": nil}
	media, _, _ := strings.Cut(strings.ToLower(content), ";")
	_, multipart := payload["_logos_multipart"].(map[string]any)
	text := strings.HasPrefix(media, "text/") || media == "application/x-subrip"
	jsonType := media == "" || media == "application/json" || strings.HasSuffix(media, "+json")
	speech := strings.HasSuffix(target, "/v1/audio/speech")
	if speech && response.StatusCode < 400 && !jsonType && !text {
		out["body_encoding"], out["body_base64"] = "base64", base64.StdEncoding.EncodeToString(raw)
	} else if multipart && response.StatusCode < 400 && text {
		out["body"] = string(raw)
	} else if (!multipart || response.StatusCode >= 400 || jsonType) && json.Valid(raw) {
		out["body"] = json.RawMessage(raw)
	} else if multipart && response.StatusCode < 400 {
		out["body_encoding"], out["body_base64"] = "base64", base64.StdEncoding.EncodeToString(raw)
	} else {
		out["body"] = strings.ToValidUTF8(string(raw), "�")
	}
	if trace != nil {
		trace.end("relay.parse", startTime)
		out["perf"] = trace
	}
	return nil, out, nil
}
