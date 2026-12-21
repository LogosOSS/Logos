package inference

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

func streamWorker(t *testing.T, ctx context.Context, registry *worker.Registry, f routingFixture) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			_ = registry.Serve(ctx, conn, worker.Admission{Provider: int64(f.provider), Worker: "fixture"})
		}
	}))
	t.Cleanup(server.Close)
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.CloseNow() })
	status := fmt.Sprintf(`{"type":"status","runtime":{"lanes":[{"model":%q,"lane_id":"main","runtime_state":"loaded"}]}}`, f.name)
	if err := wsjson.Write(ctx, peer, json.RawMessage(status)); err != nil {
		t.Fatal(err)
	}
	for {
		if snap, err := registry.Snapshot(int64(f.provider)); err == nil && snap.HasStatus {
			return peer
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
}

func TestLocalStreamTermination(t *testing.T) {
	f := newRoutingFixture(t)
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
	for _, tc := range []struct {
		name, path, media, chunk, ending string
		readErr                          error
		status                           string
	}{
		{"complete", "chat/completions", "text/event-stream", delta + "data: [DONE]\n\n", "end", nil, "success"},
		{"missing final event", "chat/completions", "text/event-stream", delta, "end", io.ErrUnexpectedEOF, "error"},
		{"worker disconnected", "chat/completions", "text/event-stream", delta, "disconnect", io.ErrUnexpectedEOF, "error"},
		{"worker timed out", "chat/completions", "text/event-stream", delta, "timeout", io.ErrUnexpectedEOF, "error"},
		{"interrupted speech", "audio/speech", "audio/mpeg", "partial", "disconnect", io.ErrUnexpectedEOF, "error"},
		{"terminal provider error", "messages", "text/event-stream", "event: error\ndata: {\"type\":\"error\"}\n\n", "end", nil, "error"},
		{"initial rejection", "chat/completions", "application/json", "", "reject", nil, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			live := &monitoring.Live{Secret: "fixture"}
			api := API{
				DB: f.db, Candidates: f.candidates, Auth: &identity.Public{Store: identity.Postgres{DB: f.db}},
				Workers: worker.NewRegistry(time.Minute), Live: live, StreamIdle: time.Second,
			}
			peer := streamWorker(t, ctx, api.Workers, f)
			mux := http.NewServeMux()
			api.Routes(mux)
			live.Routes(mux)
			server := httptest.NewServer(protocols.CanonicalPublicPaths(live.Tagged(mux)))
			defer server.Close()
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/"+tc.path, strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true}`, f.name)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+f.name)
			req.Header.Set("X-Logos-Client-Tag", "fixture")
			req.Header.Set("Content-Type", "application/json")
			response := make(chan *http.Response, 1)
			go func() {
				res, err := server.Client().Do(req)
				if err != nil {
					t.Error(err)
				}
				response <- res
			}()
			var cmd worker.Frame
			if err := wsjson.Read(ctx, peer, &cmd); err != nil {
				t.Fatal(err)
			}
			send := func(frame worker.Frame) {
				t.Helper()
				frame.ID = cmd.ID
				if err := wsjson.Write(ctx, peer, frame); err != nil {
					t.Fatal(err)
				}
			}
			if tc.ending == "reject" {
				send(worker.Frame{Type: "stream_end", StatusCode: 429, Error: "capacity", Body: json.RawMessage(`{"detail":"capacity"}`)})
			} else {
				send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: tc.media})
				send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(tc.chunk))})
			}
			// Wait for the HTTP client to see committed headers before disconnecting.
			res := <-response
			if res == nil {
				t.Fatal("no response headers")
			}
			defer res.Body.Close()
			switch tc.ending {
			case "end":
				send(worker.Frame{Type: "stream_end", Success: true})
			case "disconnect":
				peer.CloseNow()
			}
			data, err := io.ReadAll(res.Body)
			if !errors.Is(err, tc.readErr) {
				t.Fatalf("body %q, read error %v", data, err)
			}
			if tc.ending == "reject" {
				if res.StatusCode != 429 || !json.Valid(data) {
					t.Fatal(res.StatusCode, string(data))
				}
			} else if res.StatusCode != 200 || string(data) != tc.chunk {
				t.Fatal(res.StatusCode, string(data))
			}
			checkStreamSettlement(t, f, res.Header.Get("X-Request-ID"), tc.status)
			checkStreamCleanup(t, mux)
		})
	}
}

func checkStreamSettlement(t *testing.T, f routingFixture, id, want string) {
	t.Helper()
	var status, reason string
	var finalized bool
	if err := f.db.QueryRow("SELECT result_status,coalesce(error_message,''),cost_finalized FROM log_entry WHERE request_id=$1", id).Scan(&status, &reason, &finalized); err != nil {
		t.Fatal(err)
	}
	if !finalized || status != want || (reason != "") != (status == "error") {
		t.Errorf("ledger status %q, reason %q, finalized %v; want %q", status, reason, finalized, want)
	}
}

func checkStreamCleanup(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	for _, probe := range []struct{ method, path, body, want string }{
		{"GET", "/internal/live_streams", "", `{"streams":[]}`},
		{"POST", "/internal/client_tags/cancel", `{"tag":"fixture"}`, `{"cancelled":0}`},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(probe.method, probe.path, strings.NewReader(probe.body))
		r.Header.Set("Authorization", "Bearer fixture")
		mux.ServeHTTP(w, r)
		if strings.TrimSpace(w.Body.String()) != probe.want {
			t.Error(probe.path, w.Body.String())
		}
	}
}
