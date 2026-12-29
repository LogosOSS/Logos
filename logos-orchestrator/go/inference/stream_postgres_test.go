package inference

import (
	"context"
	"database/sql"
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

func streamWorker(t testing.TB, ctx context.Context, registry *worker.Registry, f routingFixture) *websocket.Conn {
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

func localAPI(t testing.TB, f routingFixture) *API {
	t.Helper()
	keys, err := identity.PreparePostgres(t.Context(), f.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { keys.Close() })
	queries, err := PrepareLedger(t.Context(), f.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queries.Close)
	return &API{
		DB: f.db, Candidates: f.candidates, Ledger: queries, Auth: &identity.Public{Store: keys},
		Workers: worker.NewRegistry(time.Minute), Live: &monitoring.Live{Secret: "fixture"}, Timeout: time.Second, StreamIdle: time.Second,
	}
}

func TestPreparedLookupRevalidatesKey(t *testing.T) {
	f := newRoutingFixture(t)
	keys := localAPI(t, f).Auth.Store
	ctx := t.Context()
	if key, err := keys.Lookup(ctx, f.name); err != nil || key.ID != f.key.ID {
		t.Fatalf("active key lookup failed: %v", err)
	}
	if _, err := keys.Agent(ctx, f.key.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("ordinary key accepted as an agent: %v", err)
	}
	f.exec("UPDATE api_keys SET is_active=false WHERE id=$1", f.key.ID)
	if _, err := keys.Lookup(ctx, f.name); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected revoked key to be rejected, got %v", err)
	}
}

func TestPreparedLedgerFailureStopsDispatch(t *testing.T) {
	for _, step := range []string{"insert", "route"} {
		t.Run(step, func(t *testing.T) {
			f := newRoutingFixture(t)
			api := localAPI(t, f)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			streamWorker(t, ctx, api.Workers, f)
			if step == "insert" {
				api.Ledger.insert.Close()
			} else {
				api.Ledger.route.Close()
			}
			mux := http.NewServeMux()
			api.Routes(mux)
			req := httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true}`, f.name)))
			req.Header.Set("Authorization", "Bearer "+f.name)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != 503 || !strings.Contains(rec.Body.String(), "Usage database unavailable") {
				t.Fatalf("expected ledger failure, got %d %s", rec.Code, rec.Body.String())
			}
			var total, failed int
			err := f.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE result_status='error' AND timestamp_provider_call IS NULL) FROM log_entry WHERE api_key_id=$1", f.key.ID).Scan(&total, &failed)
			if err != nil || total != failed || (step == "insert" && total != 0) || (step == "route" && total != 1) {
				t.Fatalf("unexpected ledger after %s failure: total=%d failed=%d err=%v", step, total, failed, err)
			}
		})
	}
}

func beginLocalRequest(t *testing.T, f routingFixture, path string, stream bool) (*websocket.Conn, *http.ServeMux, <-chan *http.Response, func(worker.Frame)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	api := localAPI(t, f)
	live := api.Live
	api.FirstTokens = NewFirstTokenWriter(f.db)
	done := make(chan struct{})
	go func() {
		defer close(done)
		api.FirstTokens.Run(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	peer := streamWorker(t, ctx, api.Workers, f)
	mux := http.NewServeMux()
	api.Routes(mux)
	live.Routes(mux)
	server := httptest.NewServer(protocols.CanonicalPublicPaths(live.Tagged(mux)))
	t.Cleanup(server.Close)
	req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/"+path, strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":%t}`, f.name, stream)))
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

	return peer, mux, response, send
}

func TestLocalWorkerRejectionsAndDeadlines(t *testing.T) {
	f := newRoutingFixture(t)
	for _, tc := range []struct {
		name   string
		stream bool
		frames []worker.Frame
		code   int
		status string
	}{
		{"sync deadline", false, nil, 504, "timeout"},
		{"stream first byte deadline", true, nil, 504, "timeout"},
		{"sync worker timeout", false, []worker.Frame{{Type: "command_result", Error: "Command timeout waiting for worker response"}}, 504, "timeout"},
		{"sync worker failure", false, []worker.Frame{{Type: "command_result", Error: "offline"}}, 502, "error"},
		{"sync provider timeout", false, []worker.Frame{{Type: "command_result", Success: true, Result: json.RawMessage(`{"status_code":504,"body":{"error":{"message":"no response"}}}`)}}, 504, "timeout"},
		{"sync invalid parameter", false, []worker.Frame{{Type: "command_result", Success: true, Result: json.RawMessage(`{"status_code":400,"body":{"error":{"message":"invalid timeout value"}}}`)}}, 400, "error"},
		{"chunked rejection", true, []worker.Frame{{Type: "stream_start", StatusCode: 429}, {Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(`{"detail":"busy"}`))}, {Type: "stream_end", StatusCode: 429, Error: "capacity"}}, 429, "error"},
		{"stream rejection", true, []worker.Frame{{Type: "stream_end", StatusCode: 429, Error: "capacity", Body: json.RawMessage(`{"detail":"capacity"}`)}}, 429, "error"},
		{"stream provider timeout", true, []worker.Frame{{Type: "stream_end", StatusCode: 504, Error: "no reply"}}, 504, "timeout"},
		{"empty provider timeout", true, []worker.Frame{{Type: "stream_start", StatusCode: 504}, {Type: "stream_end", Error: "lane returned HTTP 504"}}, 504, "timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, mux, response, send := beginLocalRequest(t, f, "chat/completions", tc.stream)
			for _, frame := range tc.frames {
				send(frame)
			}
			res := <-response
			if res == nil {
				t.Fatal("no response headers")
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != tc.code || !json.Valid(data) {
				t.Errorf("status %d, want %d, body %s, error %v", res.StatusCode, tc.code, data, err)
			}
			checkStreamSettlement(t, f, res.Header.Get("X-Request-ID"), tc.status)
			if tc.stream {
				var noToken bool
				err := f.db.QueryRow("SELECT time_at_first_token IS NULL FROM log_entry WHERE request_id=$1", res.Header.Get("X-Request-ID")).Scan(&noToken)
				if err != nil || !noToken {
					t.Error("rejected stream recorded a first token", err)
				}
			}
			checkStreamCleanup(t, mux)
		})
	}
}

func TestLocalWorkerSessionLostAfterDispatch(t *testing.T) {
	f := newRoutingFixture(t)
	peer, mux, response, _ := beginLocalRequest(t, f, "chat/completions", false)
	// The worker has read the command but never answers. An explicit
	// negative command_result is covered separately and remains a 502.
	peer.CloseNow()
	res := <-response
	if res == nil {
		t.Fatal("missing response after worker disconnect")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != http.StatusServiceUnavailable || !json.Valid(data) {
		t.Fatalf("got HTTP %d %q, error %v", res.StatusCode, data, err)
	}
	checkStreamSettlement(t, f, res.Header.Get("X-Request-ID"), "error")
	checkStreamCleanup(t, mux)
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
		{"worker timed out", "chat/completions", "text/event-stream", delta, "timeout", io.ErrUnexpectedEOF, "timeout"},
		{"provider timeout", "chat/completions", "text/event-stream", delta, "late504", io.ErrUnexpectedEOF, "timeout"},
		{"client cancellation", "chat/completions", "text/event-stream", delta, "cancel", io.ErrUnexpectedEOF, "error"},
		{"interrupted speech", "audio/speech", "audio/mpeg", "partial", "disconnect", io.ErrUnexpectedEOF, "error"},
		{"terminal provider error", "messages", "text/event-stream", "event: error\ndata: {\"type\":\"error\"}\n\n", "end", nil, "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, mux, response, send := beginLocalRequest(t, f, tc.path, true)
			send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: tc.media})
			send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(tc.chunk))})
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
			case "late504":
				send(worker.Frame{Type: "stream_end", StatusCode: 504, Error: "no reply"})
			case "cancel":
				r := httptest.NewRequest("POST", "/internal/client_tags/cancel", strings.NewReader(`{"tag":"fixture"}`))
				r.Header.Set("Authorization", "Bearer fixture")
				w := httptest.NewRecorder()
				mux.ServeHTTP(w, r)
				if strings.TrimSpace(w.Body.String()) != `{"cancelled":1}` {
					t.Fatal(w.Body.String())
				}
			}
			data, err := io.ReadAll(res.Body)
			if !errors.Is(err, tc.readErr) {
				t.Fatalf("body %q, read error %v", data, err)
			}
			if res.StatusCode != 200 || string(data) != tc.chunk {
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
	// A complete HTTP reply can reach the client before the handler
	// finishes its final SQL transaction. Check visibility separately.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for !finalized {
		err := f.db.QueryRowContext(ctx, "SELECT coalesce(result_status::text,''),coalesce(error_message,''),coalesce(cost_finalized,false) FROM log_entry WHERE request_id=$1", id).Scan(&status, &reason, &finalized)
		if err != nil {
			t.Fatal("waiting for settlement", err)
		}
		if !finalized {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if status != want || (reason != "") != (status != "success") {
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

func TestLocalKeepaliveBeforeWorkerReply(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.02")
	f := newRoutingFixture(t)
	f.exec("UPDATE api_keys SET log='FULL' WHERE id=$1", f.key.ID)
	f.exec("UPDATE providers SET total_vram_mb=4096 WHERE id=$1", f.provider)
	_, mux, response, send := beginLocalRequest(t, f, "chat/completions", true)
	// Wait for a flushed comment before the worker sends even its headers.
	res := <-response
	if res == nil {
		t.Fatal("no response")
	}
	defer res.Body.Close()
	id := res.Header.Get("X-Request-ID")
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" || id == "" {
		t.Fatal(res.StatusCode, res.Header)
	}
	first := make([]byte, len(keepaliveComment))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != keepaliveComment {
		t.Fatalf("first bytes %q: %v", first, err)
	}
	const delta = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}],\"usage\":{\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"})
	send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(delta))})
	send(worker.Frame{Type: "stream_end", Success: true})
	data, err := io.ReadAll(res.Body)
	body := strings.ReplaceAll(string(data), keepaliveComment, "")
	if err != nil || !strings.HasPrefix(body, ": logos-schedule ") || !strings.HasSuffix(body, "\n\n"+delta) {
		t.Fatalf("body %q: %v", body, err)
	}
	var content string
	var count int
	if err := f.db.QueryRow("SELECT response_payload->>'content', token_count FROM log_entry l JOIN usage_tokens u ON u.log_entry_id=l.id JOIN token_types tt ON tt.id=u.type_id WHERE request_id=$1 AND tt.name='completion_tokens'", id).Scan(&content, &count); err != nil || content != "hello" || count != 1 {
		t.Fatalf("logged %q tokens=%d: %v", content, count, err)
	}
	checkStreamSettlement(t, f, id, "success")
	var recorded bool
	err = f.db.QueryRow(`SELECT coalesce(
  initial_priority = priority_when_scheduled AND initial_priority IN ('low','normal','high')
  AND available_vram_mb=4096 AND utilization_at_arrival=1
  AND queue_depth_at_enqueue=0 AND queue_depth_at_schedule=0 AND queue_depth_at_arrival=0
  AND timestamp_provider_call >= timestamp_forwarding AND timestamp_provider_response >= time_at_first_token
  AND timestamp_provider_response <= timestamp_response
  AND jsonb_array_length(candidates)=1 AND (candidates->0->>'model_id')::int=model_id
  AND (candidates->0->>'provider_id')::int=provider_id AND candidates->0->>'provider_type'='logosnode'
  AND candidates->0->>'state' IS NOT NULL AND candidates->0->>'queue_depth'='0'
  AND (candidates->0->>'expected_wait_s')::real>=0, false)
  FROM log_entry CROSS JOIN LATERAL (SELECT classification_statistics#>'{routing_decision,candidates}' AS candidates) d
  WHERE request_id=$1`, id).Scan(&recorded)
	if err != nil || !recorded {
		var state string
		_ = f.db.QueryRow(`SELECT json_build_array(initial_priority,priority_when_scheduled,queue_depth_at_enqueue,queue_depth_at_schedule,queue_depth_at_arrival,available_vram_mb,utilization_at_arrival,timestamp_forwarding,timestamp_provider_call,time_at_first_token,timestamp_provider_response,timestamp_response,classification_statistics,model_id,provider_id)::text FROM log_entry WHERE request_id=$1`, id).Scan(&state)
		t.Fatalf("missing routing details or inconsistent dispatch timestamps: %v, %s", err, state)
	}
	checkStreamCleanup(t, mux)
}

func TestOutputTokenLimitSettlesReportedUsage(t *testing.T) {
	f := newRoutingFixture(t)
	_, _, reply, send := beginLocalRequest(t, f, "responses", true)
	const data = `data: {"type":"response.output_text.delta","delta":"partial"}

data: {"type":"response.incomplete","response":{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":5,"output_tokens":10,"total_tokens":15}}}

`
	send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"})
	send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(data))})
	send(worker.Frame{Type: "stream_end", Success: true})
	res := <-reply
	if res == nil {
		t.Fatal("no response")
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || string(body) != data {
		t.Fatal("truncated output", string(body), err)
	}
	var success bool
	var requests, output int
	err = f.db.QueryRow(`SELECT l.cost_finalized AND l.result_status='success' AND l.error_message IS NULL,
  sum(u.token_count) filter (where tt.name='billed_requests'),
  sum(u.token_count) filter (where tt.name='completion_tokens')
 FROM log_entry l JOIN usage_tokens u ON u.log_entry_id=l.id JOIN token_types tt ON tt.id=u.type_id
 WHERE l.request_id=$1 GROUP BY l.id`, res.Header.Get("X-Request-ID")).Scan(&success, &requests, &output)
	if err != nil || !success || requests != 1 || output != 10 {
		t.Fatal("missing billed success", success, requests, output, err)
	}
}

type blockedReply struct {
	path, result, media, contains, outcome string
	status                                 int
}

func checkBlockedReply(t *testing.T, f routingFixture, tc blockedReply) int64 {
	t.Helper()
	_, _, responses, send := beginLocalRequest(t, f, tc.path, false)

	// The command has reached the worker. Hold its ledger row until the
	// client receives the entire response, including the end of the body.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var id int64
	if err := tx.QueryRowContext(ctx, "SELECT id FROM log_entry WHERE api_key_id=$1 AND utilization_at_arrival IS NULL AND available_vram_mb IS NULL FOR UPDATE", f.key.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	send(worker.Frame{Type: "command_result", Success: true, Result: json.RawMessage(tc.result)})
	res := <-responses
	if res == nil {
		t.Fatal("missing HTTP response")
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != tc.status || res.Header.Get("Content-Type") != tc.media || !strings.Contains(string(data), tc.contains) {
		t.Fatalf("status %d, media %q, body %q, read error %v", res.StatusCode, res.Header.Get("Content-Type"), data, err)
	}
	if res.ContentLength != int64(len(data)) || (tc.media == "audio/wav" && string(data) != tc.contains) {
		t.Fatalf("length %d for %d bytes, media %q", res.ContentLength, len(data), tc.media)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("response waited for the ledger lock to expire: %v", err)
	}

	checkStreamSettlement(t, f, res.Header.Get("X-Request-ID"), tc.outcome)
	return id
}

func TestLocalErrorAndAudioCompleteWhileSettlementIsBlocked(t *testing.T) {
	for _, tc := range []blockedReply{
		{
			path: "chat/completions", status: http.StatusTooManyRequests, outcome: "error",
			result: `{"status_code":429,"body":{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}}`,
			media:  "application/json", contains: "rate limit exceeded",
		},
		{
			path: "audio/speech", status: http.StatusOK, outcome: "success",
			result: `{"status_code":200,"body":null,"body_encoding":"base64","body_base64":"/wAA","headers":{"content-type":"audio/wav"}}`,
			media:  "audio/wav", contains: "\xff\x00\x00",
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			checkBlockedReply(t, newRoutingFixture(t), tc)
		})
	}
}

func TestLocalJSONCompletesWhileSettlementIsBlocked(t *testing.T) {
	f := newRoutingFixture(t)
	id := checkBlockedReply(t, f, blockedReply{
		path: "chat/completions", status: http.StatusOK, outcome: "success",
		result: `{"status_code":200,"body":{"choices":[{"message":{"content":"fixture-ok"}}],
		"usage":{"prompt_tokens":11,"completion_tokens":7,"total_tokens":18}}}`,
		media: "application/json", contains: "fixture-ok",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var memory int32
	var active float64
	err := f.db.QueryRowContext(ctx, "SELECT available_vram_mb,utilization_at_arrival FROM log_entry WHERE id=$1", id).Scan(&memory, &active)
	if err != nil || memory != 0 || active != 1 {
		t.Fatalf("available memory=%d, active=%v: %v", memory, active, err)
	}
	var prompt, completion int
	err = f.db.QueryRowContext(ctx, `SELECT
 max(u.token_count) FILTER (WHERE tt.name='prompt_tokens'),
 max(u.token_count) FILTER (WHERE tt.name='completion_tokens')
 FROM usage_tokens u JOIN token_types tt ON tt.id=u.type_id WHERE u.log_entry_id=$1`, id).Scan(&prompt, &completion)
	if err != nil || prompt != 11 || completion != 7 {
		t.Fatalf("prompt=%d completion=%d err=%v", prompt, completion, err)
	}
}
