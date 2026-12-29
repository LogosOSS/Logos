package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type testHolds []LaneHold

func (h testHolds) LaneHolds(context.Context, int64) ([]LaneHold, error) { return h, nil }

type laneAuth struct{}

func (laneAuth) Provider(context.Context, string) (Admission, error) { return Admission{}, ErrOffline }
func (laneAuth) IsAdmin(_ context.Context, key string) (bool, error) { return key == "admin", nil }

func TestLaneReservationPreservesOtherModels(t *testing.T) {
	id := "a"
	other := "b"
	runtime := map[string]json.RawMessage{"lanes": json.RawMessage(`[{"lane_id":"a","model":"busy"},{"lane_id":"b","model":"free"}]`)}
	holds := []LaneHold{{Model: "busy", Lane: "a", ModelScoped: true}}
	for _, tc := range []struct {
		action  string
		request laneRequest
		allowed bool
	}{
		{"apply_lanes", laneRequest{}, false}, {"sleep_lane", laneRequest{Lane: &id}, false}, {"wake_lane", laneRequest{Lane: &other}, true},
		{"reconfigure_lane", laneRequest{Lane: &other, Updates: map[string]any{"model": "busy"}}, false},
	} {
		if got := mutationHeld(holds, runtime, tc.action, tc.request); (got == "") != tc.allowed {
			t.Fatalf("%s = %q", tc.action, got)
		}
	}
	if mutationHeld([]LaneHold{{}}, runtime, "wake_lane", laneRequest{Lane: &other}) == "" {
		t.Fatal("legacy recovery lost its whole-worker hold")
	}
}

func TestLaneCommandValidatesAndForwardsWorkerOutcome(t *testing.T) {
	reg := NewRegistry(time.Minute)
	mux := http.NewServeMux()
	api := API{Registry: reg, Identities: laneAuth{}, AllowInsecure: true, LaneHolds: testHolds{}}
	api.Routes(mux)
	server := httptest.NewServer(mux)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	token, err := reg.Issue(Admission{Provider: 17, Worker: "gpu"})
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+nodePath+"session?token="+token, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	status := residentFixture()
	status["lanes"].([]any)[0].(map[string]any)["lane_id"] = "a"
	raw, err := json.Marshal(Frame{Type: "status", Runtime: coldRuntime(t, status)})
	if err != nil || conn.Write(ctx, websocket.MessageText, raw) != nil {
		t.Fatal("could not publish worker status")
	}
	// The HTTP upgrade can finish before Serve registers the worker.
	for {
		if snap, err := reg.Snapshot(17); err == nil && snap.HasStatus {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	receive := make(chan error, 1)
	go func() {
		for i := 0; i < 2; i++ {
			_, data, err := conn.Read(ctx)
			if err != nil {
				receive <- err
				return
			}
			var cmd struct {
				Action string
				ID     string `json:"cmd_id"`
				Params map[string]any
			}
			if err = json.Unmarshal(data, &cmd); err != nil {
				receive <- err
				return
			}
			if cmd.Action != "sleep_lane" || cmd.Params["lane_id"] != "a" || cmd.Params["mode"] != "wait" || cmd.Params["level"] != float64(1) {
				t.Errorf("command %s", data)
			}
			result := json.RawMessage(`{"success":true}`)
			if i == 0 {
				result = json.RawMessage(`{"ok":false,"error":"worker calibrating"}`)
			}
			raw, _ := json.Marshal(Frame{Type: "command_result", ID: cmd.ID, Success: true, Result: result})
			if err = conn.Write(ctx, websocket.MessageText, raw); err != nil {
				receive <- err
				return
			}
		}
		receive <- nil
	}()
	for _, tc := range []struct {
		body string
		code int
		text string
	}{
		{`{"logos_key":"ordinary","provider_id":17,"lane_id":"a"}`, 403, "Admin"},
		{`{"logos_key":"admin","provider_id":17}`, 422, "Invalid"},
		{`{"logos_key":"admin","provider_id":88,"lane_id":"a"}`, 503, "No active"},
		{`{"logos_key":"admin","provider_id":17,"lane_id":"a"}`, 502, "worker calibrating"},
		{`{"logos_key":"admin","provider_id":17,"lane_id":"a"}`, 200, "success"},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest("POST", nodePath+"lanes/sleep", strings.NewReader(tc.body)))
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.text) {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
	}
	if err := <-receive; err != nil {
		t.Fatal(err)
	}
}
