package worker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestIssuedInferenceAcknowledgement(t *testing.T) {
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
				r := NewRegistry(time.Hour)
				s, err := r.attach(t.Context(), nil, Admission{Provider: 1})
				if err != nil {
					t.Fatal(err)
				}
				defer s.stop(ErrOffline)
				h := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
				peer, _, err := websocket.Dial(t.Context(), "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: h}})
				if err != nil {
					t.Fatal(err)
				}
				defer peer.CloseNow()
				defer s.conn.CloseNow()
				const reply = `{"status_code":200,"body":{"usage":{"total_tokens":12}}}`
				for range 64 {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					var msg struct {
						ID     string `json:"cmd_id"`
						Action string
					}
					read := make(chan error, 1)
					go func() { read <- wsjson.Read(t.Context(), peer, &msg) }()
					sent := func() {
						if err := <-read; err != nil || msg.Action != "infer" || msg.ID == "" {
							t.Fatal(msg, err)
						}
						deliver := func() {
							if err := r.receive(s, Frame{Type: "command_result", ID: msg.ID, Success: true, Result: json.RawMessage(reply)}); err != nil {
								t.Fatal(err)
							}
						}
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
					}
					frame, err := r.issueCommand(ctx, ctx, 1, "infer", nil, s, commandHooks{sent: sent})
					cancel()
					if tc.onTime {
						if err != nil || !frame.Success || string(frame.Result) != reply {
							t.Fatal("lost worker response", err)
						}
					} else if !errors.Is(err, tc.stop) || frame.Success {
						t.Fatalf("late result after %v: success=%t err=%v", tc.stop, frame.Success, err)
					}
					if len(s.pending) != 0 {
						t.Fatal("stale registration")
					}
				}
			})
		})
	}
}
