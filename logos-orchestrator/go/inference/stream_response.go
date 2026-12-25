package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"strings"

	"logos.local/orchestrator/monitoring"
)

// A worker can report an HTTP error before producing the first event.
// Keep the response uncommitted until the protocol is known.
type streamResponse struct {
	firstTokens *FirstTokenWriter
	logID       int64
	dst         http.ResponseWriter
	live        *monitoring.Live
	request     string
	usage       *tracking
	sent        bool
	prefix      []byte
	binaryMedia string
	binarySize  int64
}

func (s *streamResponse) consume(chunk []byte, _ int, media string) error {
	if len(chunk) == 0 {
		return nil
	}
	if s.usage.firstToken == nil {
		s.usage.firstToken = s.usage.contentTime()
		s.firstTokens.offer(s.logID, *s.usage.firstToken)
	}
	if s.usage.path == "v1/audio/speech" {
		mt, _, err := mime.ParseMediaType(media)
		if err == nil && (strings.HasPrefix(mt, "audio/") || mt == "application/octet-stream") {
			if !s.sent {
				s.usage.first = s.usage.firstToken
				s.binaryMedia = mt
			}
			s.binarySize += int64(len(chunk))
			return s.send(chunk, media)
		}
	}
	if !s.sent {
		s.prefix = append(s.prefix, chunk...)
		if len(s.prefix) > 1<<20 {
			return errors.New("invalid upstream stream prefix")
		}
		trim := bytes.TrimSpace(s.prefix)
		if len(trim) < 5 || !(bytes.HasPrefix(trim, []byte("data:")) || bytes.HasPrefix(trim, []byte("event:")) || trim[0] == ':') {
			return nil
		}
		chunk, s.prefix = s.prefix, nil
	}
	if err := s.usage.feed(chunk); err != nil {
		return err
	}
	s.live.Progress(s.request, s.usage.counts["prompt_tokens"], max(s.usage.deltas, s.usage.counts["completion_tokens"]))
	if !s.sent {
		s.dst.Header().Set("Cache-Control", "no-cache")
	}
	return s.send(chunk, "text/event-stream")
}

func (s *streamResponse) send(data []byte, media string) error {
	if !s.sent {
		s.dst.Header().Set("Content-Type", media)
		s.dst.WriteHeader(http.StatusOK)
		s.sent = true
	}
	if n, err := s.dst.Write(data); err != nil || n != len(data) {
		return errClientWrite
	}
	err := http.NewResponseController(s.dst).Flush()
	if err != nil && !errors.Is(err, http.ErrNotSupported) {
		return errClientWrite
	}
	return nil
}

func (s *streamResponse) finish(ctx context.Context, transferErr error, payload map[string]any, estimateDisconnect bool) error {
	closed := clientClosed(ctx, transferErr)
	if s.binaryMedia != "" {
		if closed {
			s.usage.returned = nil
		}
		if s.usage.full {
			s.usage.response, _ = json.Marshal(map[string]any{"binary_response": true, "content_type": s.binaryMedia, "size": s.binarySize})
		}
		return transferErr
	}
	if s.usage.called != nil && closed {
		// The socket may close after valid usage JSON but before the SSE
		// delimiter. A torn JSON fragment cannot replace earlier measurements.
		var incomplete *json.SyntaxError
		if err := s.usage.finishEvent(); err != nil && !errors.As(err, &incomplete) {
			return err
		}
		if !s.usage.terminal {
			s.usage.returned = nil
		}
		if estimateDisconnect && s.usage.clientDisconnect(ctx, transferErr, payload) {
			return errors.New("Client disconnected mid-stream; upstream generation cancelled")
		}
	}
	return s.usage.end(ctx, transferErr)
}
