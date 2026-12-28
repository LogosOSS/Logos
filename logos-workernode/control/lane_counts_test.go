package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type countTestEngine struct {
	testEngine
	mu                 sync.Mutex
	revision, countRev uint64
	counts             map[string]int
	changed            chan struct{}
	key                string
	calibrating        bool
	fail               chan struct{}
}

func (e *countTestEngine) BridgeStatus() (uint64, uint64, map[string]int, <-chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.revision, e.countRev, maps.Clone(e.counts), e.changed
}

func (e *countTestEngine) Hello(ctx context.Context) map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	h := e.testEngine.Hello(ctx)
	h["calibration_key_hashes"] = map[string]string{"model": e.key}
	h["calibrating"] = e.calibrating
	return h
}

func (e *countTestEngine) Runtime(context.Context) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fail != nil {
		close(e.fail)
		e.fail = nil
		return nil, fmt.Errorf("synthetic sampling failure")
	}
	lanes := []map[string]any{}
	total := 0
	for id, n := range e.counts {
		lanes = append(lanes, map[string]any{"lane_id": id, "active_requests": n})
		total += n
	}
	return map[string]any{"lanes": lanes, "lifecycle_revision": e.revision,
		"capacity": map[string]any{"active_requests": total}}, nil
}

func countTestHub(t testing.TB, ctx context.Context, enabled bool) (string, <-chan *websocket.Conn) {
	t.Helper()
	peer := make(chan *websocket.Conn, 1)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeAPI+"auth" {
			fmt.Fprint(w, `{"worker_id":"assigned","session_token":"fixture"}`)
			return
		}
		opts := &websocket.AcceptOptions{}
		if enabled {
			opts.Subprotocols = []string{"logos-counts-v1"}
		}
		c, err := websocket.Accept(w, r, opts)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		peer <- c
		<-ctx.Done()
	}))
	t.Cleanup(hub.Close)
	return hub.URL, peer
}

func TestWorkerLaneCounts(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("negotiated=%t", enabled), func(t *testing.T) {
			e := &countTestEngine{revision: 3, counts: map[string]int{"a": 0, "b": 0}, changed: make(chan struct{})}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			url, peer := countTestHub(t, ctx, enabled)
			b := newBridge(bridgeConfig{URL: url, Key: "fixture", AllowInsecureHTTP: true, Refresh: time.Hour, Heartbeat: time.Hour}, e)
			done := make(chan error, 1)
			go func() { done <- b.runSession(ctx) }()
			var c *websocket.Conn
			select {
			case c = <-peer:
			case err := <-done:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			defer func() { cancel(); <-done }()
			read := func(want string) map[string]any {
				t.Helper()
				_, data, err := c.Read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var frame map[string]any
				if err = json.Unmarshal(data, &frame); err != nil || frame["type"] != want {
					t.Fatalf("want %s, got %s (%v)", want, data, err)
				}
				return frame
			}
			update := func(change func()) {
				e.mu.Lock()
				defer e.mu.Unlock()
				change()
				e.countRev++
				close(e.changed)
				e.changed = make(chan struct{})
			}
			read("hello")
			read("status")
			for _, n := range []int{1, 1, 0} {
				update(func() { e.counts["a"] = n })
				if enabled {
					f := read("lane_counts")
					if len(f) != 2 || !maps.Equal(f["counts"].(map[string]any), map[string]any{"a": float64(n), "b": float64(0)}) {
						t.Fatal(f)
					}
				} else {
					f := read("status")
					if f["runtime"].(map[string]any)["capacity"].(map[string]any)["active_requests"] != float64(n) {
						t.Fatal(f)
					}
				}
			}
			update(func() { e.key = "changed" })
			if f := read("status"); f["key_report"] == nil {
				t.Fatal(f)
			}
			update(func() { e.calibrating = true })
			if f := read("status"); f["calibrating"] != true {
				t.Fatal(f)
			}
			update(func() { e.revision++ })
			read("status")
			if !enabled {
				return
			}
			update(func() { e.counts = map[string]int{"a": 0, "c": 1} })
			read("status")
			failed := make(chan struct{})
			update(func() { e.revision++; e.fail = failed })
			select {
			case <-failed:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			update(func() { e.counts["c"] = 0 })
			if f := read("status"); f["runtime"].(map[string]any)["lifecycle_revision"] != 5.0 {
				t.Fatal(f)
			}
			update(func() { e.counts["a"] = 1 })
			read("lane_counts")
		})
	}
}

func TestLaneCountsRequireExactBasis(t *testing.T) {
	a, b := map[string]any{"lane_id": "a"}, map[string]any{"lane_id": "b"}
	counts := map[string]int{"a": 1, "b": 0}
	if sameCountLanes(nil, 0, counts) {
		t.Fatal("missing full report accepted")
	}
	for _, lanes := range []any{[]map[string]any{a, a}, []map[string]any{a}, []any{a, nil}, []any{a, b, b}} {
		if sameCountLanes(map[string]any{"lifecycle_revision": uint64(1), "lanes": lanes}, 1, counts) {
			t.Fatalf("accepted %v", lanes)
		}
	}
	for _, lanes := range []any{[]map[string]any{a, b}, []any{b, a}} {
		r := map[string]any{"lifecycle_revision": uint64(1), "lanes": lanes}
		if !sameCountLanes(r, 1, counts) || sameCountLanes(r, 2, counts) {
			t.Fatalf("unexpected basis check for %v", lanes)
		}
	}
}

func countTestSession(t testing.TB, enabled bool) (*workerSession, *websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	url, peer := countTestHub(t, ctx, enabled)
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), &websocket.DialOptions{Subprotocols: []string{laneCountsProtocol}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	s := &workerSession{ctx: ctx, stop: cancel, b: &bridge{engine: &testEngine{}}, conn: conn, id: "worker-a"}
	select {
	case c := <-peer:
		c.SetReadLimit(-1)
		return s, c
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return nil, nil
}

func TestFullStatusAfterLaneCounts(t *testing.T) {
	s, peer := countTestSession(t, true)
	rt := map[string]any{"lanes": []map[string]any{{"lane_id": "a", "active_requests": 0}}, "lifecycle_revision": uint64(1)}
	for _, counts := range []map[string]int{nil, {"a": 1}, nil} {
		if err := s.status(rt, false, counts); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Second)
		_, data, err := peer.Read(ctx)
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		var f map[string]any
		if json.Unmarshal(data, &f) != nil || (f["type"] == "status") != (counts == nil) {
			t.Fatalf("unexpected frame %s", data)
		}
	}
}

func BenchmarkWorkerLaneCounts(b *testing.B) {
	for _, enabled := range []bool{false, true} {
		b.Run(fmt.Sprintf("negotiated=%t", enabled), func(b *testing.B) {
			s, peer := countTestSession(b, enabled)
			counts := map[string]int{}
			lanes := []map[string]any{}
			profiles := map[string]any{}
			for i := range 5 {
				id := fmt.Sprintf("lane-%d", i)
				counts[id] = i % 2
				hist := map[string]int{}
				for j := range 24 {
					hist[fmt.Sprintf("%.2f", .1*float64(j))] = 4 * j
				}
				lanes = append(lanes, map[string]any{"lane_id": id, "model": id, "active_requests": 0, "runtime_state": "loaded", "backend_metrics": map[string]any{"ttft_histogram": hist, "e2e_latency_histogram": hist, "tpot_histogram": hist}})
				fields := map[string]float64{}
				for j := range 96 {
					fields[fmt.Sprintf("metric_%d", j)] = float64(j) / 31
				}
				profiles[id] = fields
			}
			rt := map[string]any{"lanes": lanes, "lifecycle_revision": uint64(1), "capacity": map[string]any{"active_requests": 0}, "model_profiles": profiles}
			if err := s.status(rt, true, nil); err != nil {
				b.Fatal(err)
			}
			if _, _, err := peer.Read(s.ctx); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			size := 0
			for b.Loop() {
				if s.conn.Subprotocol() == laneCountsProtocol && !sameCountLanes(s.lastRuntime, 1, counts) {
					b.Fatal("stale runtime")
				}
				if err := s.status(s.lastRuntime, true, counts); err != nil {
					b.Fatal(err)
				}
				_, data, err := peer.Read(s.ctx)
				if err != nil {
					b.Fatal(err)
				}
				size = len(data)
			}
			b.ReportMetric(float64(size), "payload-B/op")
		})
	}
}
