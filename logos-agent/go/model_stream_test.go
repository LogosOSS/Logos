package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A real client and Unix socket let a disconnect propagate through both transports.
func requestLocalStream(t *testing.T, ctx context.Context, handler http.HandlerFunc) (*http.Response, error) {
	t.Helper()
	dir, err := os.MkdirTemp("", "gw-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketDir := filepath.Join(dir, "logos-agent-local")
	if err := os.Mkdir(socketDir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(socketDir, "gateway.sock"))
	if err != nil {
		t.Fatal(err)
	}
	gateway := http.Server{Handler: handler}
	go gateway.Serve(listener)
	t.Cleanup(func() { gateway.Close() })
	core := httptest.NewTLSServer(setup(t, fixtureStore{}, dir))
	t.Cleanup(core.Close)
	const path = "/worker/v1/model/local/v1/messages"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, core.URL+path, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = request(path, "").Header
	req.Header.Set("X-Logos-Worker-Address", "127.0.0.1")
	return core.Client().Do(req)
}

func TestModelGatewayReleasesCancelledRequests(t *testing.T) {
	const event = "data: first\n\n"
	for _, phase := range []string{"waiting", "streaming"} {
		t.Run(phase, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			client, cancel := context.WithCancel(ctx)
			defer cancel()
			released := make(chan struct{})
			res, err := requestLocalStream(t, client, func(w http.ResponseWriter, r *http.Request) {
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				if phase == "waiting" {
					cancel() // Client disconnects before the model sends response headers.
				} else {
					io.WriteString(w, event)
					w.(http.Flusher).Flush()
				}
				select {
				case <-r.Context().Done():
					close(released)
				case <-ctx.Done():
				}
			})
			if res != nil {
				defer res.Body.Close()
			}
			if phase == "waiting" {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancelled request, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				first := make([]byte, len(event))
				if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != event {
					t.Fatalf("first event %q: %v", first, err)
				}
				cancel()
			}
			select {
			case <-released:
			case <-ctx.Done():
				t.Fatal("gateway still serving after client disconnect")
			}
		})
	}
}

func TestModelGatewayPropagatesInterruptedStream(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	const event = "data: first\n\n"
	res, err := requestLocalStream(t, ctx, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		io.WriteString(w, event)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	if string(got) != event || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("partial stream %q: %v", got, err)
	}
}
