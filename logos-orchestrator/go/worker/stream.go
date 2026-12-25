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

// StreamTiming belongs to a single dispatch, including retries. Sent stays
// zero if the command never reached the socket.
type StreamTiming struct {
	Sent, Ended time.Time
}

// StreamChunk records arrival at the WebSocket reader, before any waiting
// for the HTTP client to consume earlier chunks.
type StreamChunk struct {
	Data    []byte
	Status  int
	Media   string
	Arrived time.Time
}

type streamEvent struct {
	StreamChunk
	final *Frame
}

type commandStream struct {
	timing   StreamTiming // owned by the consumer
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
	at := time.Now()
	if f.Type == "stream_end" {
		// An empty upstream error may carry its HTTP status only in stream_start.
		if f.StatusCode == 0 && q.status >= 400 {
			f.StatusCode = q.status
		}
		q.ended = true
		q.events <- streamEvent{StreamChunk: StreamChunk{Arrived: at}, final: &f}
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
	q.events <- streamEvent{StreamChunk: StreamChunk{Data: chunk, Status: q.status, Media: q.media, Arrived: at}}
	return nil
}

// Stream delivers worker response bytes as they arrive. A terminal worker error
// carries its status and structured body for conversion to the provider dialect.
func (r *Registry) Stream(ctx context.Context, provider int64, action string, params map[string]any, idle time.Duration, consume func([]byte) error) error {
	_, err := r.stream(ctx, provider, action, params, idle, func(chunk StreamChunk) error { return consume(chunk.Data) }, nil)
	return err
}

func (r *Registry) stream(ctx context.Context, provider int64, action string, params map[string]any, idle time.Duration, consume func(StreamChunk) error, expected *session) (StreamTiming, error) {
	if idle < time.Second {
		idle = time.Second
	}
	if params == nil {
		params = map[string]any{}
	}
	id := randomID()
	wire, err := json.Marshal(map[string]any{"type": "command", "cmd_id": id, "action": action, "params": params})
	if err != nil {
		return StreamTiming{}, err
	}
	r.mu.Lock()
	s, err := r.active(provider)
	if err != nil {
		r.mu.Unlock()
		return StreamTiming{}, err
	}
	if expected != nil && expected != s {
		r.mu.Unlock()
		return StreamTiming{}, ErrOffline
	}
	q := &commandStream{events: make(chan streamEvent, r.StreamLimits.Chunks+1)}
	s.streams[id] = q
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(s.streams, id)
		s.buffered -= q.buffered
		cancel := !q.timing.Sent.IsZero() && !q.ended && r.sessions[provider] == s
		supported := s.canCancel
		r.mu.Unlock()
		if cancel && supported {
			go r.cancelCommand(s, id)
		} else if cancel && r.metrics != nil {
			r.metrics.cancellation.WithLabelValues("unsupported").Inc()
		}
	}()
	if err := s.writeCommand(ctx, wire); err != nil {
		return StreamTiming{}, err
	}
	q.timing.Sent = time.Now()
	err = r.consumeStream(ctx, s, q, idle, consume)
	if q.timing.Ended.IsZero() {
		// Timeout, transport loss or local cancellation without a final frame.
		q.timing.Ended = time.Now()
	}
	return q.timing, err
}

func (r *Registry) consumeStream(ctx context.Context, s *session, q *commandStream, idle time.Duration, consume func(StreamChunk) error) error {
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
				return q.interrupted(s)
			}
			sessionDone = nil
		case <-timer.C:
			return fmt.Errorf("stream timeout waiting for worker response after %s: %w", idle, context.DeadlineExceeded)
		case e := <-q.events:
			if err := ctx.Err(); err != nil {
				return err
			}
			// A fast response can race the return from the socket write.
			if e.Arrived.Before(q.timing.Sent) {
				e.Arrived = q.timing.Sent
			}
			if e.final != nil {
				q.timing.Ended = e.Arrived
				return streamResult(e.final)
			}
			r.mu.Lock()
			// A buffered chunk and disconnection may both win the select.
			// Drop partial replies from an interrupted stream.
			if !q.ended && s.life.Err() != nil {
				r.mu.Unlock()
				return q.interrupted(s)
			}
			q.buffered -= len(e.Data)
			s.buffered -= len(e.Data)
			r.mu.Unlock()
			if err := consume(e.StreamChunk); err != nil {
				return err
			}
			timer.Reset(idle)
		}
	}
}

func (q *commandStream) interrupted(s *session) error {
	if at := s.stoppedAt.Load(); at != nil {
		q.timing.Ended = *at
		if at.Before(q.timing.Sent) {
			q.timing.Ended = q.timing.Sent
		}
	}
	return context.Cause(s.life)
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
