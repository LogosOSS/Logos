package inference

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"io"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"logos.local/orchestrator/worker"
)

func TestLocalStreamProviderTimestamps(t *testing.T) {
	f := newRoutingFixture(t)
	t.Setenv("LOGOSNODE_PRETOKEN_RETRY_BACKOFF_S", "0.01")
	const content = "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n"
	const done = "data: [DONE]\n\n"
	for _, tc := range []struct {
		name, initial, extra string
		retry, timeout       bool
	}{
		{"combined final chunk", content + done, "", false, false},
		{"role before content", "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n", content + done, false, false},
		{"late provider timeout", content, "", false, true},
		{"new dispatch after retry", content + done, "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, _, responses, send := beginLocalRequest(t, f, "chat/completions", true)
			var retryAfter time.Time
			if tc.retry {
				retryAfter = time.Now().Truncate(time.Microsecond)
				send(worker.Frame{Type: "stream_end", Error: "temporary failure"})
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				defer cancel()
				var next struct {
					ID     string `json:"cmd_id"`
					Action string `json:"action"`
				}
				if err := wsjson.Read(ctx, peer, &next); err != nil || next.Action != "infer_stream" {
					t.Fatal("missing second command", next.Action, err)
				}
				send = func(frame worker.Frame) {
					t.Helper()
					frame.ID = next.ID
					if err := wsjson.Write(ctx, peer, frame); err != nil {
						t.Fatal(err)
					}
				}
			}
			send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"})
			chunk := func(data string) {
				send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(data))})
			}
			chunk(tc.initial)
			res := <-responses
			if res == nil {
				t.Fatal("no response")
			}
			defer res.Body.Close()
			data := make([]byte, len(tc.initial))
			if _, err := io.ReadFull(res.Body, data); err != nil || string(data) != tc.initial {
				t.Fatal("first chunk", err)
			}
			firstDelivered := time.Now()
			if tc.extra != "" {
				chunk(tc.extra)
			}
			ack := time.Now().Truncate(time.Microsecond)
			end := worker.Frame{Type: "stream_end", Success: true}
			var readErr error
			if tc.timeout {
				end = worker.Frame{Type: "stream_end", StatusCode: 504, Error: "timeout"}
				readErr = io.ErrUnexpectedEOF
			}
			send(end)
			rest, err := io.ReadAll(res.Body)
			if !errors.Is(err, readErr) || string(rest) != tc.extra {
				t.Fatal("stream termination", err)
			}
			var called, first, returned, settled time.Time
			err = f.db.QueryRow(`SELECT timestamp_provider_call, time_at_first_token,
    timestamp_provider_response, timestamp_response FROM log_entry WHERE request_id=$1`,
				res.Header.Get("X-Request-ID")).Scan(&called, &first, &returned, &settled)
			if err != nil {
				t.Fatal(err)
			}
			if called.Before(retryAfter) || first.Before(called) || first.After(firstDelivered) || returned.Before(first) || settled.Before(returned) {
				t.Errorf("wrong order: retry after %v, call %v, first %v, delivered %v, returned %v, settled %v", retryAfter, called, first, firstDelivered, returned, settled)
			}
			if tc.extra != "" && returned.Before(firstDelivered.Truncate(time.Microsecond)) {
				t.Error("provider response predates the last chunk")
			}
			if tc.timeout && returned.Before(ack) {
				t.Error("provider timeout omitted waiting for the failure")
			}
			if !tc.timeout && tc.extra == "" && !returned.Equal(first) {
				t.Errorf("single chunk included %v of acknowledgement delay", returned.Sub(first))
			}
		})
	}
}

func TestPendingFirstTokenMatchesSettlement(t *testing.T) {
	f := newRoutingFixture(t)
	_, _, responses, send := beginLocalRequest(t, f, "chat/completions", true)
	send(worker.Frame{Type: "stream_start", StatusCode: 200, ContentType: "text/event-stream"})
	initial := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n"
	send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte(initial))})
	res := <-responses
	if res == nil {
		t.Fatal("no response")
	}
	defer res.Body.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var live sql.NullTime
	id := res.Header.Get("X-Request-ID")
	for !live.Valid {
		err := f.db.QueryRowContext(ctx, "SELECT time_at_first_token FROM log_entry WHERE request_id=$1 AND result_status IS NULL", id).Scan(&live)
		if err != nil {
			t.Fatal("missing timestamp on pending stream", err)
		}
		if !live.Valid {
			time.Sleep(5 * time.Millisecond)
		}
	}
	send(worker.Frame{Type: "stream_chunk", Chunk: base64.StdEncoding.EncodeToString([]byte("data: [DONE]\n\n"))})
	send(worker.Frame{Type: "stream_end", Success: true})
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Fatal(err)
	}
	var settled time.Time
	var key int64
	if err := f.db.QueryRow("SELECT id,time_at_first_token FROM log_entry WHERE request_id=$1 AND result_status='success'", id).Scan(&key, &settled); err != nil || !settled.Equal(live.Time) {
		t.Fatal("live timestamp changed during settlement", err)
	}
	// A delayed live update cannot fill a finalized row without a timestamp.
	f.exec("UPDATE log_entry SET time_at_first_token=NULL WHERE id=$1", key)
	if err := NewFirstTokenWriter(f.db).update(ctx, firstToken{key, time.Now()}); err != nil {
		t.Fatal(err)
	}
	var empty bool
	if err := f.db.QueryRow("SELECT time_at_first_token IS NULL FROM log_entry WHERE id=$1", key).Scan(&empty); err != nil || !empty {
		t.Fatal("late update changed a closed record", err)
	}
}

func TestFullFirstTokenQueueKeepsTimestampForSettlement(t *testing.T) {
	writer := NewFirstTokenWriter(nil)
	for i := range cap(writer.queue) {
		writer.offer(int64(i), time.Now())
	}
	reply := streamResponse{dst: httptest.NewRecorder(), usage: &tracking{}, firstTokens: writer}
	now := time.Now()
	reply.usage.chunkAt = now
	if err := reply.consume([]byte("data: [DONE]\n\n"), 200, "text/event-stream"); err != nil {
		t.Fatal(err)
	}
	if !reply.sent || reply.usage.firstToken == nil || !reply.usage.firstToken.Equal(now) || writer.deferred.Load() != 1 {
		t.Fatal("full queue affected stream delivery or final timestamp")
	}
}

func TestClientCloseOnlyRecordsCompletedProviderResponse(t *testing.T) {
	for _, tc := range []struct {
		path               string
		terminal, estimate bool
	}{
		{"v1/chat/completions", true, true},
		{"v1/chat/completions", false, true},
		{"v1/audio/transcriptions", true, false},
		{"v1/audio/translations", false, false},
		{"v1/audio/speech", false, false},
	} {
		sent := time.Now()
		arrived := sent.Add(time.Second)
		usage := &tracking{chunkAt: arrived, path: tc.path}
		response := streamResponse{usage: usage}
		if tc.terminal {
			if err := usage.feed([]byte("data: [DONE]")); err != nil {
				t.Fatal(err)
			}
		}
		if tc.path == "v1/audio/speech" {
			response.binaryMedia = "audio/mpeg"
		}
		response.recordTiming(t.Context(), worker.StreamTiming{Sent: sent, Ended: sent.Add(2 * time.Second)}, errClientWrite)
		err := response.finish(t.Context(), errClientWrite, nil, tc.estimate)
		if tc.terminal && (err != nil || usage.returned == nil || !usage.returned.Equal(arrived)) {
			t.Error("lost terminal arrival on client close", tc.path, err)
		}
		if !tc.terminal && (err == nil || usage.returned != nil) {
			t.Error("recorded a complete provider response for cancellation", tc.path, err)
		}
		if usage.disconnected != (tc.estimate && !tc.terminal) {
			t.Error("unexpected disconnect estimate", tc.path)
		}
	}
}

func TestUnsentStreamClearsProvisionalCall(t *testing.T) {
	f := newRoutingFixture(t)
	ctx := t.Context()
	store := ledger{db: f.db}
	rec, err := store.begin(ctx, f.key, httptest.NewRequest("POST", "/v1/chat/completions", nil), nil, "", time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.routed(ctx, rec, int64(f.model), int64(f.provider), true, false); err != nil {
		t.Fatal(err)
	}
	if err := store.settle(ctx, rec, observation{}, "timeout", "dispatch timeout"); err != nil {
		t.Fatal(err)
	}
	var ok bool
	err = f.db.QueryRow(`SELECT timestamp_forwarding IS NOT NULL AND timestamp_provider_call IS NULL
 AND timestamp_provider_response IS NULL AND result_status='timeout' FROM log_entry WHERE id=$1`, rec.id).Scan(&ok)
	if err != nil || !ok {
		t.Fatal("provisional call survived unsent timeout", err)
	}
}
