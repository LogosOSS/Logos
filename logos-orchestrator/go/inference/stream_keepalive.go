package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/protocols"
)

const keepaliveComment = ": keepalive\n\n"

func isWhisper(requested, resolved string) bool {
	return strings.Contains(strings.ToLower(requested), "whisper") ||
		strings.Contains(strings.ToLower(resolved), "whisper")
}

func supportsKeepalive(path, requested, resolved string) bool {
	switch path {
	case "v1/chat/completions", "v1/completions", protocols.Messages, protocols.Responses:
		return strings.TrimSpace(requested) != "" && !isWhisper(requested, resolved)
	}
	return false
}

// Delay commitment until a keepalive or provider event. Fast admission
// failures keep their HTTP status and ordinary streams retain scheduling headers.
type keepaliveWriter struct {
	dst      http.ResponseWriter
	header   http.Header // handler-owned until WriteHeader
	ctx      context.Context
	cancel   context.CancelFunc
	path, id string
	interval time.Duration

	mu        sync.Mutex // serializes the timer with every access to dst
	timer     *time.Timer
	early     bool
	code      int
	tail      [3]byte
	lastWrite time.Time
}

func startKeepalive(w http.ResponseWriter, r *http.Request, path, id string) (*keepaliveWriter, *http.Request) {
	interval := Seconds(os.Getenv("LOGOS_STREAM_KEEPALIVE_S"))
	if interval == 0 {
		interval = 15 * time.Second
	}
	ctx, cancel := context.WithCancel(r.Context())
	s := &keepaliveWriter{dst: w, header: w.Header().Clone(), ctx: ctx, cancel: cancel, path: path, id: id, interval: interval}
	s.mu.Lock()
	s.timer = time.AfterFunc(interval, s.tick)
	s.mu.Unlock()
	return s, r.WithContext(ctx)
}

func (s *keepaliveWriter) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancel()
	s.timer.Stop()
}

func (s *keepaliveWriter) tick() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil || s.code >= 400 {
		return
	}
	if left := s.interval - time.Since(s.lastWrite); left > 0 {
		s.timer.Reset(left)
		return
	}
	// A worker can split an event or its LF/CRLF delimiter across writes.
	if s.code == 0 || bytes.HasSuffix(s.tail[:], []byte("\n\n")) || string(s.tail[:]) == "\n\r\n" {
		if !s.early && s.code == 0 {
			s.dst.Header().Set("X-Request-ID", s.id)
			s.dst.Header().Set("Content-Type", "text/event-stream")
			s.dst.Header().Set("Cache-Control", "no-cache")
			s.dst.WriteHeader(http.StatusOK)
			s.early = true
		}
		_, err := io.WriteString(s.dst, keepaliveComment)
		if err != nil || http.NewResponseController(s.dst).Flush() != nil {
			s.cancel()
			return
		}
	}
	s.timer.Reset(s.interval)
}

func (s *keepaliveWriter) Header() http.Header { return s.header }

func (s *keepaliveWriter) WriteHeader(code int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commit(code)
}

func (s *keepaliveWriter) commit(code int) {
	if s.code != 0 {
		return
	}
	s.code = code
	if !s.early {
		maps.Copy(s.dst.Header(), s.header)
		s.dst.WriteHeader(code)
	}
}

func (s *keepaliveWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commit(http.StatusOK)
	if s.early && s.code >= 400 {
		return len(p), s.writeError(p)
	}
	if s.early && s.lastWrite.IsZero() {
		if err := s.writeSchedule(); err != nil {
			return 0, err
		}
	}
	n, err := s.dst.Write(p)
	s.lastWrite = time.Now()
	// Keep just the suffix needed to recognize a blank line.
	for _, b := range p[max(0, n-len(s.tail)):n] {
		s.tail = [3]byte{s.tail[1], s.tail[2], b}
	}
	return n, err
}

func (s *keepaliveWriter) FlushError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return http.NewResponseController(s.dst).Flush()
}

func (s *keepaliveWriter) writeProviderError(p []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.header.Set("Content-Type", "text/event-stream")
	s.header.Set("Cache-Control", "no-cache")
	s.commit(http.StatusOK)
	if err := s.writeError(p); err != nil {
		s.cancel()
	}
}

// Both error paths write a single normalized JSON object. Once a keepalive
// has committed the HTTP status, use the client's in-stream error format.
func (s *keepaliveWriter) writeError(p []byte) error {
	if s.path == protocols.Messages {
		var body struct{ Error json.RawMessage }
		if err := json.Unmarshal(p, &body); err != nil {
			return err
		}
		_, err := fmt.Fprintf(s.dst, "event: error\ndata: {\"type\":\"error\",\"error\":%s}\n\n", body.Error)
		return err
	}
	_, err := fmt.Fprintf(s.dst, "data: %s\n\ndata: [DONE]\n\n", bytes.TrimSpace(p))
	return err
}

func (s *keepaliveWriter) writeSchedule() error {
	var fields []string
	for _, k := range []string{"x-logos-ettft-ms", "x-logos-ettft-tier", "x-logos-warmth-state"} {
		if v := s.header.Get(k); v != "" {
			fields = append(fields, k+"="+v)
		}
	}
	if len(fields) == 0 {
		return nil
	}
	_, err := fmt.Fprintf(s.dst, ": logos-schedule %s\n\n", strings.Join(fields, " "))
	return err
}
