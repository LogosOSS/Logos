package inference

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/worker"
)

// A client tag can cancel the request while the HTTP connection remains open.
func TestTaggedCancellationBeforeWorkerReply(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "60")
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			f := newRoutingFixture(t)
			_, mux, response, _ := beginLocalRequest(t, f, "chat/completions", stream)
			w := httptest.NewRecorder()
			req := httptest.NewRequest("POST", "/internal/client_tags/cancel", strings.NewReader(`{"tag":"fixture"}`))
			req.Header.Set("Authorization", "Bearer fixture")
			mux.ServeHTTP(w, req)
			if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"cancelled":1}` {
				t.Fatal(w.Code, w.Body)
			}
			res := <-response
			if res == nil {
				t.Fatal("no response")
			}
			defer res.Body.Close()
			body, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 499 || !json.Valid(body) || !strings.Contains(string(body), "Client closed request") {
				t.Fatalf("HTTP %d: %s (%v)", res.StatusCode, body, err)
			}
			id := res.Header.Get("X-Request-ID")
			checkStreamSettlement(t, f, id, "error")
			checkStreamCleanup(t, mux)
			if stream {
				var billed, estimated, prompt int
				err = f.db.QueryRow(`SELECT max(token_count) FILTER(WHERE tt.name='billed_requests'),
  max(token_count) FILTER(WHERE tt.name='usage_estimated'),max(token_count) FILTER(WHERE tt.name='prompt_tokens')
  FROM usage_tokens u JOIN log_entry l ON l.id=u.log_entry_id JOIN token_types tt ON tt.id=u.type_id
  WHERE l.request_id=$1`, id).Scan(&billed, &estimated, &prompt)
				if err != nil || billed != 1 || estimated != 1 || prompt < 1 {
					t.Fatalf("billed=%d estimated=%d prompt=%d: %v", billed, estimated, prompt, err)
				}
			}
		})
	}
}

func TestQueuedCancellationClosesUnforwardedRequest(t *testing.T) {
	f := newRoutingFixture(t)
	ctx, stop := context.WithTimeout(t.Context(), 8*time.Second)
	defer stop()
	live := &monitoring.Live{Secret: "fixture"}
	a := API{Workers: worker.NewRegistry(time.Minute), DB: f.db, Candidates: f.candidates, Live: live}
	streamWorker(t, ctx, a.Workers, f)
	hold, err := a.Workers.AcquireWarm(ctx, []int64{int64(f.provider)}, f.name, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	client, cancel := context.WithCancel(ctx)
	defer cancel()
	r := httptest.NewRequestWithContext(client, "POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q}`, f.name)))
	r.Header.Set("X-Logos-Client-Tag", "fixture")
	mux := http.NewServeMux()
	live.Routes(mux)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	handler := live.Tagged(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.execute(w, r, "v1/chat/completions", f.key, time.Now(), false)
	}))
	go func() {
		defer close(done)
		handler.ServeHTTP(w, r)
	}()
	for {
		if _, n := a.Workers.QueueDepth(f.name); n == 1 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("request did not queue")
		case <-done:
			t.Fatalf("unexpected early response %d", w.Code)
		case <-time.After(time.Millisecond):
		}
	}
	// The recent-requests feed needs the provisional destination while
	// the only available slot is occupied. No provider work has started.
	var queued bool
	err = f.db.QueryRowContext(ctx, `SELECT model_id=$2 AND provider_id IS NOT DISTINCT FROM $3
 AND timestamp_forwarding IS NULL AND timestamp_provider_call IS NULL
 AND result_status IS NULL AND timestamp_response IS NULL AND cost_finalized IS NOT TRUE
 FROM log_entry WHERE api_key_id=$1`, f.key.ID, f.model, f.provider).Scan(&queued)
	if err != nil || !queued {
		t.Errorf("missing queued target or early dispatch: %v", err)
	}
	cancel()
	select {
	case <-ctx.Done():
		t.Fatal("request did not stop")
	case <-done:
	}
	if n, _ := a.Workers.QueueDepth(f.name); n != 0 || w.Code != 499 {
		t.Fatalf("queue %d, status %d", n, w.Code)
	}
	checkStreamCleanup(t, mux)
	var entries, closed int
	err = f.db.QueryRow(`SELECT count(*), count(*) FILTER(WHERE result_status='error' AND timestamp_response IS NOT NULL
       AND error_message='Request interrupted before it was forwarded.' AND timestamp_provider_call IS NULL
       AND timestamp_provider_response IS NULL AND response_payload IS NULL AND cost_finalized IS NOT TRUE
       AND NOT EXISTS(SELECT FROM usage_tokens WHERE log_entry_id=l.id))
       FROM log_entry l WHERE api_key_id=$1`, f.key.ID).Scan(&entries, &closed)
	if err != nil || entries != 1 || closed != 1 {
		t.Fatalf("entries %d, interrupted %d: %v", entries, closed, err)
	}
}
