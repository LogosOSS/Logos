package worker

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestStreamsMultiplexedOnWorkerConnection(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	r := NewRegistry(time.Minute)
	r.StreamLimits = StreamLimits{Chunks: 2, ChunkBytes: 20, StreamBytes: 30, SessionBytes: 40}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		conn, err := websocket.Accept(w, req, nil)
		if err == nil {
			_ = r.Serve(req.Context(), conn, Admission{Provider: 1})
		}
	}))
	defer server.Close()
	sock, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sock.CloseNow()
	send := func(v any) {
		t.Helper()
		if err := wsjson.Write(ctx, sock, v); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		t.Helper()
		var v map[string]any
		if err := wsjson.Read(ctx, sock, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	send(map[string]any{"type": "hello", "worker_id": "ready", "actions": []string{"cancel_command"}})
	for {
		s, err := r.Snapshot(1)
		if err == nil && s.Worker == "ready" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	call := func(ctx context.Context, consume func([]byte) error) (string, <-chan error) {
		done := make(chan error, 1)
		go func() { done <- r.Stream(ctx, 1, "infer_stream", nil, 2*time.Second, consume) }()
		cmd := read()
		if cmd["action"] != "infer_stream" {
			t.Fatal(cmd)
		}
		return cmd["cmd_id"].(string), done
	}
	chunk := func(id, text string) {
		send(map[string]string{"type": "stream_chunk", "cmd_id": id, "chunk_b64": base64.StdEncoding.EncodeToString([]byte(text))})
	}
	received := make(chan string, 2)
	id, done := call(ctx, func(b []byte) error { received <- string(b); return nil })
	second, denied := call(ctx, func([]byte) error { t.Error("denied stream produced content"); return nil })
	chunk(id, "data: hello\n\n")
	select {
	case b := <-received:
		if b != "data: hello\n\n" {
			t.Fatal(b)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	send(map[string]any{"type": "stream_end", "cmd_id": second, "success": false, "error": "bad request", "status_code": 400, "body": map[string]string{"detail": "bad"}})
	var streamErr *StreamError
	if err := <-denied; !errors.As(err, &streamErr) || streamErr.Status != 400 || string(streamErr.Body) != `{"detail":"bad"}` {
		t.Fatal(err)
	}
	send(map[string]any{"type": "stream_end", "cmd_id": id, "success": true})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	aborted, cancel := context.WithCancel(ctx)
	id, done = call(aborted, func([]byte) error { return nil })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	cmd := read()
	if cmd["action"] != "cancel_command" || cmd["params"].(map[string]any)["target_cmd_id"] != id {
		t.Fatal(cmd)
	}
	id, done = call(ctx, func([]byte) error { return nil })
	chunk(id, strings.Repeat("X", 25))
	if err := <-done; err == nil || !strings.Contains(err.Error(), "overflow") {
		t.Fatal(err)
	}
}

func TestConsumerBufferLimits(t *testing.T) {
	r := NewRegistry(time.Minute)
	r.StreamLimits = StreamLimits{Chunks: 2, ChunkBytes: 4, StreamBytes: 6, SessionBytes: 8}
	client := session{}
	first := commandStream{events: make(chan streamEvent, 3)}
	other := commandStream{events: make(chan streamEvent, 3)}
	add := func(s *commandStream, data string) error {
		return r.enqueue(&client, s, Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(data))})
	}
	if err := add(&first, "1234"); err != nil {
		t.Fatal(err)
	}
	if err := add(&first, "1234"); err == nil || !strings.Contains(err.Error(), "stream byte") {
		t.Fatal(err)
	}
	if err := add(&other, "1234"); err != nil {
		t.Fatal(err)
	}
	if err := add(&first, "1"); err == nil || !strings.Contains(err.Error(), "session stream") {
		t.Fatal(err)
	}
	if err := add(&first, ""); err != nil {
		t.Fatal(err)
	}
	if err := add(&first, ""); err == nil || !strings.Contains(err.Error(), "chunk count") {
		t.Fatal(err)
	}
	if err := r.enqueue(&client, &first, Frame{Type: "stream_end", Success: true}); err != nil || len(first.events) != 3 || !first.ended {
		t.Fatal(err)
	}
}

func TestStreamCompletionSurvivesWorkerDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal *Frame
	}{
		{"completed", &Frame{Type: "stream_end", Success: true}},
		{"rejected", &Frame{Type: "stream_end", StatusCode: 429, Error: "busy"}},
		{"interrupted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(time.Minute)
			life, stop := context.WithCancelCause(t.Context())
			s := &session{life: life}
			q := &commandStream{events: make(chan streamEvent, r.StreamLimits.Chunks+1)}
			const content = "ordered final bytes delivered before disconnect"
			for _, b := range []byte(content) {
				chunk := base64.StdEncoding.EncodeToString([]byte{b})
				if err := r.enqueue(s, q, Frame{Type: "stream_chunk", Chunk: chunk}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.terminal != nil {
				if err := r.enqueue(s, q, *tc.terminal); err != nil {
					t.Fatal(err)
				}
			}
			stop(ErrOffline)
			var got strings.Builder
			err := r.consumeStream(t.Context(), s, q, time.Second, func(chunk StreamChunk) error {
				got.Write(chunk.Data)
				return nil
			})
			if tc.terminal == nil {
				if !errors.Is(err, ErrOffline) || got.Len() != 0 {
					t.Fatalf("unfinished stream delivered %q: %v", got.String(), err)
				}
				return
			}
			if got.String() != content || q.buffered != 0 || s.buffered != 0 {
				t.Fatalf("received %q, stream bytes %d, session bytes %d, error %v", got.String(), q.buffered, s.buffered, err)
			}
			if tc.terminal.Success {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				var rejected *StreamError
				if !errors.As(err, &rejected) || rejected.Status != 429 || rejected.Message != "busy" {
					t.Fatalf("lost worker error: %v", err)
				}
			}
		})
	}
}
