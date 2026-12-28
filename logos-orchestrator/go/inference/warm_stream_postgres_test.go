package inference

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

// BenchmarkWarmFirstContent isolates statement reuse in the public handler.
// The WebSocket peer returns a fixed content event without running a model.
// ns/op includes stream completion. The TTFT metrics stop at the content line.
func BenchmarkWarmFirstContent(b *testing.B) {
	for _, prepared := range []bool{false, true} {
		b.Run(fmt.Sprintf("prepared=%t", prepared), func(b *testing.B) {
			f := newRoutingFixture(b)
			f.exec("UPDATE teams SET default_local_rpm_limit=NULL,default_local_tpm_limit=NULL WHERE id=$1", *f.key.Team)
			api := localAPI(b, f)
			if !prepared {
				api.Auth.Store = identity.Postgres{DB: f.db}
				api.Ledger = LedgerQueries{}
			}
			ctx, cancel := context.WithCancel(b.Context())
			defer cancel()
			api.FirstTokens = NewFirstTokenWriter(f.db)
			done := make(chan struct{})
			go func() {
				defer close(done)
				api.FirstTokens.Run(ctx)
			}()
			b.Cleanup(func() { <-done })
			const event = `data: {"choices":[{"delta":{"content":"ok"}}],"usage":{"completion_tokens":1}}`
			serveWarmEvent(b, ctx, api, f, event)
			mux := http.NewServeMux()
			api.Routes(mux)
			server := httptest.NewServer(protocols.CanonicalPublicPaths(api.Live.Tagged(mux)))
			defer server.Close()
			server.Client().Timeout = 5 * time.Second
			payload := fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":%q}]}`, f.name, strings.Repeat("test ", 112))
			const warmup = 20
			for range warmup {
				warmFirstContent(b, ctx, server, f.name, payload, event)
			}
			var samples []time.Duration
			for b.Loop() {
				samples = append(samples, warmFirstContent(b, ctx, server, f.name, payload, event))
			}
			var count int
			err := f.db.QueryRow("SELECT count(*) FROM log_entry WHERE api_key_id=$1 AND result_status='success' AND time_at_first_token IS NOT NULL", f.key.ID).Scan(&count)
			if err != nil || count != warmup+len(samples) {
				b.Fatalf("settled %d of %d streams: %v", count, warmup+len(samples), err)
			}
			slices.Sort(samples)
			for _, p := range []int{50, 95, 99} {
				b.ReportMetric(float64(samples[(len(samples)*p-1)/100])/float64(time.Millisecond), fmt.Sprintf("ms/TTFT-p%d", p))
			}
		})
	}
}

func serveWarmEvent(b *testing.B, ctx context.Context, api *API, f routingFixture, event string) {
	peer := streamWorker(b, ctx, api.Workers, f)
	chunk := base64.StdEncoding.EncodeToString([]byte(event + "\n\ndata: [DONE]\n\n"))
	go func() {
		for {
			var cmd worker.Frame
			if wsjson.Read(ctx, peer, &cmd) != nil {
				return
			}
			for _, frame := range []worker.Frame{
				{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"},
				{Type: "stream_chunk", Chunk: chunk},
				{Type: "stream_end", Success: true},
			} {
				frame.ID = cmd.ID
				if wsjson.Write(ctx, peer, frame) != nil {
					return
				}
			}
		}
	}()
}

func warmFirstContent(b *testing.B, ctx context.Context, server *httptest.Server, key, payload, event string) time.Duration {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/chat/completions", strings.NewReader(payload))
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	res, err := server.Client().Do(req)
	if err != nil {
		b.Fatal(err)
	}
	defer res.Body.Close()
	scan := bufio.NewScanner(res.Body)
	for scan.Scan() {
		if res.StatusCode == http.StatusOK && scan.Text() == event {
			elapsed := time.Since(start)
			if _, err := io.Copy(io.Discard, res.Body); err != nil {
				b.Fatal(err)
			}
			return elapsed
		}
	}
	b.Fatalf("missing content, status %d, error %v", res.StatusCode, scan.Err())
	return 0
}
