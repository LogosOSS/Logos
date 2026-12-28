package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type repository struct{}

func (repository) Provider(_ context.Context, key string) (Admission, error) {
	if key != "worker-key" {
		return Admission{}, sql.ErrNoRows
	}
	return Admission{Provider: 3, Worker: "gpu"}, nil
}
func (repository) IsAdmin(_ context.Context, key string) (bool, error) {
	return key == "administrator", nil
}

func TestCanceledCallsDoNotWriteQueuedFrames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry(time.Minute)
		s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer s.stop(ErrOffline)
		s.writing <- struct{}{}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 2)
		go func() { _, err := r.Command(ctx, 1, "infer", nil); done <- err }()
		go func() { done <- r.Stream(ctx, 1, "infer_stream", nil, time.Second, nil) }()
		synctest.Wait()
		if len(s.pending) != 1 || len(s.streams) != 1 {
			t.Fatal("expected both calls to wait for the writer")
		}
		cancel()
		for range 2 {
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		}
		if len(s.pending) != 0 || len(s.streams) != 0 {
			t.Fatal("canceled calls remained registered")
		}
		<-s.writing
		if err := s.writeCommand(ctx, nil); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	})
}

func TestWebSocketSessionAndCommands(t *testing.T) {
	r := NewRegistry(time.Minute)
	mux := http.NewServeMux()
	a := API{Registry: r, Identities: repository{}, AllowInsecure: true}
	a.Routes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	post := func(path, body string, want int) map[string]any {
		t.Helper()
		resp, err := server.Client().Post(server.URL+nodePath+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Fatalf("%s => %d %+v", path, resp.StatusCode, v)
		}
		return v
	}
	post("auth", `{"shared_key":"invalid"}`, 404)
	open := func() *websocket.Conn {
		t.Helper()
		v := post("auth", `{"shared_key":"worker-key","capabilities_models":["demo","demo"]}`, 200)
		url := v["ws_url"].(string)
		c, _, err := websocket.Dial(ctx, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, resp, err := websocket.Dial(ctx, url, nil); err == nil || resp == nil || resp.StatusCode != 403 {
			t.Fatal("ticket accepted twice", err)
		}
		t.Cleanup(func() { c.CloseNow() })
		return c
	}
	c := open()
	send := func(data any) {
		t.Helper()
		if err := wsjson.Write(ctx, c, data); err != nil {
			t.Fatal(err)
		}
	}
	send(map[string]any{"type": "hello", "worker_id": "gpu", "actions": []string{"cancel_command"}})
	send(map[string]any{"type": "status", "runtime": map[string]any{"lanes": []any{"lane"}, "devices": map[string]any{"count": 1}}})
	send(map[string]any{"type": "event", "event": map[string]any{"name": "ready"}})
	for {
		snap, err := r.Snapshot(3)
		if err == nil && len(snap.Events) == 1 {
			if !snap.HasStatus || len(snap.Capabilities) != 1 || len(snap.Configured) != 1 {
				t.Fatalf("%+v", snap)
			}
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	post("status", `{"logos_key":"ordinary","provider_id":3}`, 403)
	for _, path := range []string{"lanes", "devices", "status"} {
		post(path, `{"logos_key":"administrator","provider_id":3}`, 200)
	}
	post("status", `{"logos_key":"administrator","provider_id":4}`, 503)
	replies := make(chan Frame, 1)
	go func() { result, _ := r.Command(ctx, 3, "get_runtime", nil); replies <- result }()
	var cmd map[string]any
	if err := wsjson.Read(ctx, c, &cmd); err != nil {
		t.Fatal(err)
	}
	send(map[string]any{"type": "command_result", "cmd_id": cmd["cmd_id"], "success": true, "result": map[string]any{"ok": true}})
	if f := <-replies; !f.Success || string(f.Result) != `{"ok":true}` {
		t.Fatalf("%+v", f)
	}

	rollback := json.RawMessage(`{"success":false,"errors":["load failed","restore failed"],"rolled_back":false,"lanes":[],"actions":[]}`)
	go func() { result, _ := r.Command(ctx, 3, "apply_lanes", nil); replies <- result }()
	if err := wsjson.Read(ctx, c, &cmd); err != nil || cmd["action"] != "apply_lanes" {
		t.Fatal(cmd, err)
	}
	send(map[string]any{"type": "command_result", "cmd_id": cmd["cmd_id"], "success": true, "result": rollback})
	if f := <-replies; f.Success || !f.rejected || len(f.Errors) != 2 || !strings.Contains(f.Error, "load failed") || string(f.Result) != string(rollback) {
		t.Fatalf("lost lane failure details: %+v", f)
	}

	aborted, stop := context.WithCancel(ctx)
	errCh := make(chan error, 1)
	go func() { _, err := r.Command(aborted, 3, "inference", nil); errCh <- err }()
	if err := wsjson.Read(ctx, c, &cmd); err != nil {
		t.Fatal(err)
	}
	id := cmd["cmd_id"]
	stop()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := wsjson.Read(ctx, c, &cmd); err != nil || cmd["action"] != "cancel_command" || cmd["params"].(map[string]any)["target_cmd_id"] != id {
		t.Fatal(cmd, err)
	}

	// A replacement session owns the provider and wakes pending waiters.
	go func() { _, err := r.Command(ctx, 3, "get_runtime", nil); errCh <- err }()
	if err := wsjson.Read(ctx, c, &cmd); err != nil {
		t.Fatal(err)
	}
	replacement := open()
	if err := <-errCh; err == nil {
		t.Fatal("displaced command succeeded")
	}
	replacement.CloseNow()
}
func TestIdentityTransportAndExpiry(t *testing.T) {
	networks, err := TrustedNetworks("10.0.0.0/8, ::1/128")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TrustedNetworks("bad"); err == nil {
		t.Fatal("invalid CIDR")
	}
	r := NewRegistry(time.Minute)
	a := API{Registry: r, Identities: repository{}, TrustedProxies: networks}
	req := httptest.NewRequest(http.MethodPost, nodePath+"auth", strings.NewReader(`{"shared_key":"worker-key"}`))
	req.Header.Set("X-Forwarded-Proto", "https")
	req.RemoteAddr = "203.0.113.8:1234"
	rec := httptest.NewRecorder()
	a.auth(rec, req)
	if rec.Code != 400 {
		t.Fatal(rec.Code)
	}
	req.RemoteAddr = "10.1.2.3:1234"
	req.Header.Set("X-Forwarded-Proto", "wss")
	if a.secure(req, false) || !a.secure(req, true) {
		t.Fatal("scheme trust")
	}
	r.tickets["expired"] = ticket{expires: time.Now().Add(-time.Second)}
	if _, ok := r.Consume("expired"); ok {
		t.Fatal("accepted expired ticket")
	}
	r.sessions[2] = &session{Snapshot: Snapshot{Provider: 2, Worker: "live", Heartbeat: time.Now()}}
	if _, err := r.Issue(Admission{Provider: 2, Worker: "other"}); err == nil {
		t.Fatal("conflicting ticket")
	}
	r.sessions[2].Heartbeat = time.Now().Add(-2 * time.Minute)
	if _, err := r.Snapshot(2); err != ErrStale {
		t.Fatal(err)
	}
	if _, err := r.Issue(Admission{Provider: 2, Worker: "other"}); err != nil {
		t.Fatal(err)
	}
}

func TestHelloUpdatesOnlyAdvertisedActions(t *testing.T) {
	r := NewRegistry(time.Minute)
	s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop(ErrOffline)
	for _, tc := range []struct {
		actions []string
		want    bool
	}{
		{nil, false},
		{[]string{"cancel_command", "add_lane"}, true},
		{nil, true},
		{[]string{}, false},
	} {
		if err := r.receive(s, Frame{Type: "hello", Actions: tc.actions}); err != nil {
			t.Fatal(err)
		}
		if s.canCancel != tc.want || s.actions["add_lane"] != tc.want {
			t.Fatalf("hello actions %#v: cancellation %t, negotiated %v", tc.actions, s.canCancel, s.actions)
		}
	}
}

func TestAcknowledgedCommandSurvivesDisconnect(t *testing.T) {
	r := NewRegistry(time.Minute)
	s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop(ErrOffline)
	result := newPendingCommand(t.Context(), "get_lanes")
	s.pending["call"] = result
	if err := r.receive(s, Frame{Type: "command_result", ID: "call", StatusCode: 409, Error: "rejected"}); err != nil {
		t.Fatal(err)
	}
	s.stop(ErrOffline)
	got, err := s.awaitCommandResult(t.Context(), result)
	if err != nil || got.StatusCode != 409 || got.Error != "rejected" {
		t.Fatalf("worker result lost on disconnect: %+v, %v", got, err)
	}
	if _, err := s.awaitCommandResult(t.Context(), result); !errors.Is(err, ErrOffline) {
		t.Fatal("missing response did not report disconnection", err)
	}
}

// A runner can lose ownership while the worker's usage is already buffered.
// Only the time of receipt determines whether the answer was on time.
func TestInferenceReplyWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		onTime bool
		stop   error
	}{
		{"before cancellation", true, context.Canceled},
		{"after cancellation", false, context.Canceled},
		{"before timeout", true, context.DeadlineExceeded},
		{"after timeout", false, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := NewRegistry(time.Minute)
				s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
				if err != nil {
					t.Fatal(err)
				}
				defer s.stop(ErrOffline)
				const reply = `{"status_code":200,"body":{"usage":{"total_tokens":12}}}`
				deliver := func() {
					if err := r.receive(s, Frame{Type: "command_result", ID: "line", Success: true, Result: json.RawMessage(reply)}); err != nil {
						t.Fatal(err)
					}
				}
				// Exercise both choices when the response and context are ready.
				for range 64 {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					p := newPendingCommand(ctx, "infer")
					s.pending["line"] = p
					if tc.onTime {
						deliver()
					}
					if tc.stop == context.DeadlineExceeded {
						time.Sleep(2 * time.Second)
					}
					cancel()
					if !tc.onTime {
						deliver()
					}
					frame, err := s.awaitCommandResult(ctx, p)
					if tc.onTime {
						if err != nil || !frame.Success || string(frame.Result) != reply {
							t.Fatal("lost worker response", err)
						}
					} else if !errors.Is(err, tc.stop) || frame.Success || len(p.reply) != 0 {
						t.Fatalf("late result after %v: success=%t err=%v buffered=%d", tc.stop, frame.Success, err, len(p.reply))
					}
				}
			})
		})
	}
}

func TestControlCommandCancellationDoesNotWaitForReply(t *testing.T) {
	r := NewRegistry(time.Minute)
	s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer s.stop(ErrOffline)
	for _, action := range []string{"cancel_command", "apply_lanes", "start_calibration_session"} {
		ctx, cancel := context.WithCancel(t.Context())
		p := newPendingCommand(ctx, action)
		cancel()
		if _, err := s.awaitCommandResult(ctx, p); !errors.Is(err, context.Canceled) || p.inference != nil {
			t.Fatal("unconfirmed control command survived cancellation", action, err)
		}
	}
}
