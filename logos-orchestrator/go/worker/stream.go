package worker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type StreamLimits struct {
	Chunks, ChunkBytes, StreamBytes, SessionBytes int
}

func DefaultStreamLimits() StreamLimits {
	return StreamLimits{Chunks: 512, ChunkBytes: 1 << 20, StreamBytes: 8 << 20, SessionBytes: 64 << 20}
}

type StreamError struct {
	Message string
	Status  int
	Body    json.RawMessage
}

func (e *StreamError) Error() string {
	if e.Status < 400 || e.Status > 599 {
		return e.Message
	}
	if e.Message == "" {
		return fmt.Sprintf("Provider HTTP %d", e.Status)
	}
	return fmt.Sprintf("Provider HTTP %d: %s", e.Status, e.Message)
}

type streamEvent struct {
	status int
	media  string
	chunk  []byte
	final  *Frame
}

type commandStream struct {
	started  bool
	status   int
	media    string
	events   chan streamEvent
	buffered int
	ended    bool
}

// enqueue runs under the registry lock. Each stream has a reserved terminal
// slot, so a busy consumer never blocks the WebSocket reader for other calls.
func (r *Registry) enqueue(s *session, q *commandStream, f Frame) error {
	if f.Type == "stream_end" {
		// An empty upstream error may carry its HTTP status only in stream_start.
		if f.StatusCode == 0 && q.status >= 400 {
			f.StatusCode = q.status
		}
		q.ended = true
		q.events <- streamEvent{final: &f}
		return nil
	}
	l := r.StreamLimits
	if len(f.Chunk) > base64.StdEncoding.EncodedLen(l.ChunkBytes) {
		return errors.New("Worker stream buffer overflow: chunk byte limit exceeded")
	}
	chunk, err := base64.StdEncoding.DecodeString(f.Chunk)
	if err != nil {
		chunk = []byte{}
	}
	switch {
	case len(chunk) > l.ChunkBytes:
		return errors.New("Worker stream buffer overflow: chunk byte limit exceeded")
	case len(q.events) >= l.Chunks:
		return errors.New("Worker stream buffer overflow: stream chunk count limit exceeded")
	case len(chunk) > l.StreamBytes-q.buffered:
		return errors.New("Worker stream buffer overflow: stream byte limit exceeded")
	case len(chunk) > l.SessionBytes-s.buffered:
		return errors.New("Worker stream buffer overflow: session stream byte limit exceeded")
	}
	q.buffered += len(chunk)
	s.buffered += len(chunk)
	q.events <- streamEvent{chunk: chunk, status: q.status, media: q.media}
	return nil
}

// Stream delivers worker response bytes as they arrive. A terminal worker error
// carries its status and structured body for conversion to the provider dialect.
func (r *Registry) Stream(ctx context.Context, provider int64, action string, params map[string]any, idle time.Duration, consume func([]byte) error) error {
	_, err := r.stream(ctx, provider, action, params, idle, func(chunk []byte, _ int, _ string) error { return consume(chunk) }, nil)
	return err
}

func (r *Registry) stream(ctx context.Context, provider int64, action string, params map[string]any, idle time.Duration, consume func([]byte, int, string) error, expected *session) (bool, error) {
	if idle < time.Second {
		idle = time.Second
	}
	if params == nil {
		params = map[string]any{}
	}
	id := randomID()
	wire, err := json.Marshal(map[string]any{"type": "command", "cmd_id": id, "action": action, "params": params})
	if err != nil {
		return false, err
	}
	r.mu.Lock()
	s, err := r.active(provider)
	if err != nil {
		r.mu.Unlock()
		return false, err
	}
	if expected != nil && expected != s {
		r.mu.Unlock()
		return false, ErrOffline
	}
	q := &commandStream{events: make(chan streamEvent, r.StreamLimits.Chunks+1)}
	s.streams[id] = q
	r.mu.Unlock()
	var sent bool
	defer func() {
		r.mu.Lock()
		delete(s.streams, id)
		s.buffered -= q.buffered
		cancel := sent && !q.ended && r.sessions[provider] == s
		supported := s.canCancel
		r.mu.Unlock()
		if cancel && supported {
			go r.cancelCommand(s, id)
		} else if cancel && r.metrics != nil {
			r.metrics.cancellation.WithLabelValues("unsupported").Inc()
		}
	}()
	if err := s.writeCommand(ctx, wire); err != nil {
		return false, err
	}
	sent = true
	return true, r.consumeStream(ctx, s, q, idle, consume)
}

func (r *Registry) consumeStream(ctx context.Context, s *session, q *commandStream, idle time.Duration, consume func([]byte, int, string) error) error {
	timer := time.NewTimer(idle)
	defer timer.Stop()
	sessionDone := s.life.Done()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-sessionDone:
			// A queued stream_end already settled this command. Drain that
			// stream in order, even if the worker has since reconnected.
			r.mu.Lock()
			ended := q.ended
			r.mu.Unlock()
			if !ended {
				return context.Cause(s.life)
			}
			sessionDone = nil
		case <-timer.C:
			return fmt.Errorf("stream timeout waiting for worker response after %s: %w", idle, context.DeadlineExceeded)
		case e := <-q.events:
			if err := ctx.Err(); err != nil {
				return err
			}
			if e.final != nil {
				return streamResult(e.final)
			}
			r.mu.Lock()
			// A buffered chunk and disconnection may both win the select.
			// Drop partial replies from an interrupted stream.
			if !q.ended && s.life.Err() != nil {
				r.mu.Unlock()
				return context.Cause(s.life)
			}
			q.buffered -= len(e.chunk)
			s.buffered -= len(e.chunk)
			r.mu.Unlock()
			if err := consume(e.chunk, e.status, e.media); err != nil {
				return err
			}
			timer.Reset(idle)
		}
	}
}

func streamResult(f *Frame) error {
	if f.Success && f.StatusCode < 400 {
		return nil
	}
	message := f.Error
	if message == "" {
		message = "unknown worker stream error"
	}
	return &StreamError{Message: message, Status: f.StatusCode, Body: f.Body}
}
