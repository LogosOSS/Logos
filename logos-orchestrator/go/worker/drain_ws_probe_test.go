package worker

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type memoryHandshake struct {
	*httptest.ResponseRecorder
	conn net.Conn
	s    *session
}

func (h *memoryHandshake) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

func (h *memoryHandshake) RoundTrip(req *http.Request) (*http.Response, error) {
	peer, client := net.Pipe()
	h.conn = peer
	c, err := websocket.Accept(h, req, nil)
	if err != nil {
		return nil, err
	}
	h.s.conn = c
	res := h.Result()
	res.Body = client
	return res, nil
}

func TestWakeThenDrainInMemory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, s, stop := drainingPair(t, "demand")
		defer stop()
		s.writing = make(chan struct{}, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		handshake := &memoryHandshake{ResponseRecorder: httptest.NewRecorder(), s: s}
		peer, _, err := websocket.Dial(ctx, "ws://synthetic.invalid/", &websocket.DialOptions{HTTPClient: &http.Client{Transport: handshake}})
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.CloseNow()
		defer peer.CloseNow()
		read := func(action, lane string) string {
			t.Helper()
			var msg struct {
				ID     string `json:"cmd_id"`
				Action string
				Params map[string]any
			}
			if err := wsjson.Read(ctx, peer, &msg); err != nil || msg.Action != action || msg.Params["lane_id"] != lane {
				t.Fatal(msg, err)
			}
			return msg.ID
		}
		ack := func(id string) {
			if err := r.receive(s, Frame{Type: "command_result", ID: id, Success: true}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		report := func(id, state, sleep string) {
			var f map[string]any
			b, _ := json.Marshal(s.Runtime)
			if err := json.Unmarshal(b, &f); err != nil {
				t.Fatal(err)
			}
			for _, v := range f["lanes"].([]any) {
				l := v.(map[string]any)
				if l["lane_id"] == id {
					l["runtime_state"], l["sleep_state"] = state, sleep
				}
			}
			if err := r.receive(s, Frame{Type: "status", Runtime: coldRuntime(t, f)}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		leases := make(chan *WarmLease, 1)
		go func() { l, _ := r.AcquireWarm(ctx, []int64{7}, "aux", 1); leases <- l }()
		id := read("wake_lane", "aux")
		ack(id)
		r.mu.Lock()
		s.warm.active["main"] = 0
		r.wakeScheduler()
		r.mu.Unlock()
		synctest.Wait()
		if len(s.pending) > 0 || s.cold == nil || !s.residency.draining || len(leases) > 0 {
			t.Fatal("wake acknowledgment incorrectly released reservation")
		}
		report("aux", "loaded", "awake")
		l := <-leases
		if l == nil || l.Lane != "aux" {
			t.Fatal("missing aux lease")
		}
		defer l.Release()
		ack(read("sleep_lane", "main"))
		report("main", "sleeping", "sleeping")
		// This status still reports the old VRAM usage. Do not follow
		// the successful sleep with an immediate delete of the same lane.
		if len(s.pending) > 0 || s.residency.mutating() || s.cold != nil {
			t.Fatal("unsettled reservation")
		}
	})
}
