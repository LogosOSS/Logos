package worker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/prometheus/client_golang/prometheus"
)

func TestAbandonedStreamCancellationWaitsForSessionWriter(t *testing.T) {
	t.Run("client disconnected", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkQueuedCancellation(t, context.Canceled) })
	})
	t.Run("worker idle timeout", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) { checkQueuedCancellation(t, context.DeadlineExceeded) })
	})
}

func checkQueuedCancellation(t *testing.T, want error) {
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	defer stop()
	r := NewRegistry(time.Minute)
	metrics := prometheus.NewRegistry()
	r.RegisterSchedulerMetrics(metrics)
	s, err := r.attach(ctx, nil, Admission{Provider: 7})
	if err != nil {
		t.Fatal(err)
	}
	h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
	peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.CloseNow()
	defer r.detach(s)
	if err := r.receive(s, Frame{Type: "hello", Actions: []string{"cancel_command"}}); err != nil {
		t.Fatal(err)
	}
	read := func(action string) operatorCommand {
		t.Helper()
		var cmd operatorCommand
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action || cmd.ID == "" {
			t.Fatalf("want %s, got %+v err=%v", action, cmd, err)
		}
		return cmd
	}
	request, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- r.Stream(request, 7, "infer_stream", nil, time.Second, func([]byte) error { return nil })
	}()
	inference := read("infer_stream")

	// Keep the shared socket busy for longer than the acknowledgement window.
	written := make(chan error, 1)
	go func() { written <- s.writeCommand(ctx, []byte(`{"cmd_id":"other","action":"get_runtime"}`)) }()
	synctest.Wait()
	if want == context.Canceled {
		cancel()
	}
	if err := <-done; !errors.Is(err, want) {
		t.Fatal(err)
	}
	time.Sleep(11 * time.Second)
	read("get_runtime")
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	abort := read("cancel_command")
	if abort.Params["target_cmd_id"] != inference.ID {
		t.Fatalf("wrong cancellation target: %+v", abort)
	}

	// Only the time since dispatch counts. A missing reply still expires.
	if want == context.Canceled {
		time.Sleep(9 * time.Second)
		result := Frame{Type: "command_result", ID: abort.ID, Success: true, Result: []byte(`{"cancelled":true}`)}
		if err := r.receive(s, result); err != nil {
			t.Fatal(err)
		}
		waitForCancellation(t, ctx, metrics, "aborted")
	} else {
		time.Sleep(11 * time.Second)
		check, end := context.WithTimeout(ctx, time.Second)
		defer end()
		waitForCancellation(t, check, metrics, "failed")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(s.pending) != 0 || len(s.streams) != 0 || s.life.Err() != nil {
		t.Fatal("cancellation leaked or closed the worker session")
	}
}
