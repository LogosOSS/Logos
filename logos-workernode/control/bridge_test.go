package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type testEngine struct {
	port   int
	active atomic.Int32
}

func (*testEngine) AllowedMediaDomains() []string { return []string{"media.example"} }

func (e *testEngine) Command(ctx context.Context, action string, params map[string]any) (any, error) {
	if action == "get_lanes" {
		return map[string]any{"lanes": []map[string]any{{"lane_id": "model"}}}, nil
	}
	return nil, errors.New("unsupported action")
}
func (e *testEngine) Acquire(ctx context.Context, id string) (inferenceLane, error) {
	if id != "model" && id != "rust" {
		return inferenceLane{}, errors.New("unknown lane")
	}
	e.active.Add(1)
	lease := inferenceLane{Port: e.port, RustText: id == "rust"}
	if lease.RustText {
		lease.release = func() { e.Release(id) }
	}
	return lease, nil
}
func (e *testEngine) Release(string) { e.active.Add(-1) }
func (e *testEngine) Hello(context.Context) map[string]any {
	return map[string]any{"capabilities_models": []string{"model"}, "configured_models": []string{"model"}, "calibrating": false}
}
func (e *testEngine) Runtime(context.Context) (map[string]any, error) {
	return map[string]any{"lanes": []map[string]any{{"lane_id": "model", "active_requests": e.active.Load()}}}, nil
}

func TestWorkerSessionRelaysAndCancels(t *testing.T) {
	t.Setenv("LOGOS_WORKER_PERF_TRACE", "1")
	entered, disconnected := make(chan struct{}), make(chan struct{})
	lane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && r.URL.Path == "/v1/audio/speech" {
			w.Header().Set("Content-Type", "audio/wav")
			w.Write([]byte{0xff, 0, 1})
			return
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected lane request %s %s", r.Method, r.URL.Path)
		}
		var b map[string]any
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			t.Error(err)
			return
		}
		if b["wait"] == true {
			close(entered)
			<-r.Context().Done()
			close(disconnected)
			return
		}
		if b["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: synthetic\n\n")
			w.(http.Flusher).Flush()
			fmt.Fprint(w, "data: [DONE]\n\n")
		} else {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"result":"synthetic"}`)
		}
	}))
	defer lane.Close()
	u, _ := url.Parse(lane.URL)
	port, _ := strconv.Atoi(u.Port())
	engine := &testEngine{port: port}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	peer := make(chan *websocket.Conn, 1)
	core := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == nodeAPI+"auth" {
			var b struct {
				Key string `json:"shared_key"`
			}
			json.NewDecoder(r.Body).Decode(&b)
			if b.Key != "fixture" {
				t.Error("wrong worker key")
			}
			fmt.Fprint(w, `{"worker_id":"assigned","session_token":"fixture"}`)
			return
		}
		if r.URL.Path != nodeAPI+"session" || r.URL.Query().Get("token") != "fixture" {
			http.NotFound(w, r)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		peer <- c
		<-ctx.Done()
	}))
	defer core.Close()
	b := newBridge(bridgeConfig{URL: core.URL, Key: "fixture", AllowInsecureHTTP: true}, engine)
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	var c *websocket.Conn
	select {
	case c = <-peer:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	read := func() map[string]any {
		t.Helper()
		_, raw, err := c.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var frame map[string]any
		if err = json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
		return frame
	}
	send := func(v map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(v)
		if err := c.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Fatal(err)
		}
	}
	command := func(id, action string, p map[string]any) {
		send(map[string]any{"type": "command", "cmd_id": id, "action": action, "params": p})
	}
	for _, kind := range []string{"hello", "status"} {
		r := read()
		if r["type"] != kind || r["worker_id"] != "assigned" {
			t.Fatal(r)
		}
	}
	command("one", "infer", map[string]any{"lane_id": "model", "payload": map[string]string{"model": "model"}})
	r := read()
	res, ok := r["result"].(map[string]any)
	if !ok || r["success"] != true || res["status_code"] != 200.0 || res["body"].(map[string]any)["result"] != "synthetic" || engine.active.Load() != 0 {
		t.Fatal(r)
	}
	trace := res["perf"].(map[string]any)
	for _, phase := range []string{"lane.acquire", "relay.prepare", "relay.post", "lane.decrement", "relay.parse"} {
		span, ok := trace[phase].(map[string]any)
		if !ok || span["count"] != 1.0 || span["total_ns"].(float64) < 0 {
			t.Fatal(trace)
		}
	}
	for _, tc := range []struct {
		id, lane, code, message string
		path, payload           any
	}{
		{"rust-audio", "rust", "invalid_request", "text lane", "v1/audio/speech", map[string]any{"input": "hello"}},
		{"rust-path-type", "rust", "invalid_request", "path must be a string", 8, nil},
		{"blocked-media", "model", "invalid_media_url", mediaPolicyMessage, nil, map[string]any{"image_url": "https://other.example/photo"}},
		{"invalid-payload", "model", "", "payload must be an object", nil, []any{}},
		{"absent-lane", "absent", "", "unknown lane", nil, nil},
		{"control-path", "model", "", "is not allowed", "/sleep", nil},
	} {
		for _, action := range []string{"infer", "infer_stream"} {
			command(tc.id, action, map[string]any{"lane_id": tc.lane, "request_path": tc.path, "payload": tc.payload})
			frame := read()
			if frame["cmd_id"] != tc.id || engine.active.Load() != 0 {
				t.Fatal(action, tc.id, frame)
			}
			result := frame
			if action == "infer" {
				result = object(frame["result"])
			} else if frame["type"] != "stream_end" || frame["success"] != false {
				t.Fatal(frame)
			}
			if tc.code == "" {
				if frame["success"] != false || !strings.Contains(stringField(frame, "error"), tc.message) {
					t.Fatal(action, tc.id, frame)
				}
				continue
			}
			requestError := object(object(result["body"])["error"])
			if result["status_code"] != 400.0 || requestError["code"] != tc.code || !strings.Contains(stringField(requestError, "message"), tc.message) {
				t.Fatal(action, tc.id, frame)
			}
		}
	}
	command("allowed-media", "infer", map[string]any{"lane_id": "model", "payload": map[string]any{"image_url": "https://media.example/photo"}})
	if r := read(); object(r["result"])["status_code"] != 200.0 || engine.active.Load() != 0 {
		t.Fatal(r)
	}
	command("rust-chat", "infer", map[string]any{"lane_id": "rust", "payload": map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "Describe an image URL."}},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "describe", "parameters": map[string]any{
			"type": "object", "properties": map[string]any{"image_url": map[string]any{"type": "string"}},
		}}}},
	}})
	if r := read(); object(r["result"])["status_code"] != 200.0 || engine.active.Load() != 0 {
		t.Fatal(r)
	}
	command("audio", "infer", map[string]any{"lane_id": "model", "request_path": "v1/audio/speech", "payload": map[string]string{"input": "voice"}})
	audio := read()
	audioResult := audio["result"].(map[string]any)
	if audio["success"] != true || audioResult["body_encoding"] != "base64" || audioResult["body_base64"] != "/wAB" || audioResult["body"] != nil {
		t.Fatal(audio)
	}
	command("stream", "infer_stream", map[string]any{"lane_id": "model", "payload": map[string]any{"stream": true}})
	if r := read(); r["type"] != "stream_start" || r["content_type"] != "text/event-stream" {
		t.Fatal(r)
	}
	var text strings.Builder
	for {
		r := read()
		if r["type"] == "stream_end" {
			if r["success"] != true {
				t.Fatal(r)
			}
			break
		}
		if r["type"] != "stream_chunk" {
			t.Fatal(r)
		}
		data, err := base64.StdEncoding.DecodeString(stringField(r, "chunk_b64"))
		if err != nil {
			t.Fatal(err)
		}
		text.Write(data)
	}
	if text.String() != "data: synthetic\n\ndata: [DONE]\n\n" || engine.active.Load() != 0 {
		t.Fatal(text.String())
	}
	command("slow", "infer_stream", map[string]any{"lane_id": "model", "payload": map[string]any{"wait": true}})
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	command("cancel", "cancel_command", map[string]any{"target_cmd_id": "slow"})
	r = read()
	if r["result"].(map[string]any)["cancelled"] != true {
		t.Fatal(r)
	}
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("lane request remained active")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if engine.active.Load() != 0 {
		t.Fatal("lane reservation survived disconnect")
	}
}

func TestWorkerMultipartAndConfiguredMedia(t *testing.T) {
	body, mime, err := laneBody(map[string]any{"_logos_multipart": map[string]any{"fields": []any{[]any{"language", "de"}}, "files": []any{map[string]any{"filename": "sample.bin", "content_base64": "YXVkaW8="}}}})
	if err != nil || !strings.HasPrefix(mime, "multipart/form-data;") {
		t.Fatal(mime, err)
	}
	raw, _ := io.ReadAll(body)
	if !strings.Contains(string(raw), "audio") || !strings.Contains(string(raw), "language") {
		t.Fatal(string(raw))
	}
	payload := map[string]any{"content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://media.example/sample"}}}}
	if validateMedia(payload, nil, false, false) || !validateMedia(payload, []string{"media.example"}, false, false) {
		t.Fatal("media policy")
	}
}

func TestLifecycleCommandsWaitForLaneAndWorkerPredecessors(t *testing.T) {
	b := newBridge(bridgeConfig{}, &testEngine{})
	first, finishFirst := b.predecessors("add_lane", map[string]any{"model": "org/one"})
	second, finishSecond := b.predecessors("sleep_lane", map[string]any{"lane_id": "org_one"})
	other, finishOther := b.predecessors("add_lane", map[string]any{"model": "two"})
	barrier, finishBarrier := b.predecessors("apply_lanes", nil)
	follow, finishFollow := b.predecessors("delete_lane", map[string]any{"lane_id": "three"})
	if len(first) != 0 || len(second) != 1 || len(other) != 0 || len(barrier) != 2 || len(follow) != 1 {
		t.Fatal("wrong lifecycle dependencies")
	}
	select {
	case <-second[0]:
		t.Fatal("released early")
	default:
	}
	finishFirst()
	<-second[0]
	finishSecond()
	finishOther()
	for _, d := range barrier {
		<-d
	}
	finishBarrier()
	<-follow[0]
	finishFollow()
}

func TestBridgeAuthSessionAndLocalTokenFallback(t *testing.T) {
	t.Setenv("HF_TOKEN", "fixture-local")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["shared_key"] != "fixture-key" || r.URL.Path != nodeAPI+"auth" || body["configured_models"] == nil {
			t.Error("wrong bootstrap request", err)
		}
		switch calls.Add(1) {
		case 1:
			fmt.Fprint(w, `{"worker_id":"assigned","session_token":"a + b","hf_token":"fixture-remote"}`)
		case 2:
			fmt.Fprint(w, `{"ws_url":"wss://example.test/worker"}`)
		case 3:
			fmt.Fprint(w, `{"ws_url":"file:///invalid"}`)
		case 4:
			fmt.Fprint(w, `{}`)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()
	b := newBridge(bridgeConfig{URL: srv.URL, Key: "fixture-key", AllowInsecureHTTP: true, WorkerID: "local"}, &testEngine{})
	raw, id, err := b.authenticate(t.Context())
	u, parseErr := url.Parse(raw)
	if err != nil || parseErr != nil || id != "assigned" || u.Scheme != "ws" || u.Host != srv.Listener.Addr().String() || u.Path != nodeAPI+"session" || u.Query().Get("token") != "a + b" || os.Getenv("HF_TOKEN") != "fixture-remote" {
		t.Fatal("session token or remote credentials were not applied", err, parseErr)
	}
	raw, id, err = b.authenticate(t.Context())
	if err != nil || id != "local" || raw != "wss://example.test/worker" || os.Getenv("HF_TOKEN") != "fixture-local" {
		t.Fatal("fallback credentials were not restored", err)
	}
	for range 3 {
		if _, _, err := b.authenticate(t.Context()); err == nil {
			t.Fatal("invalid authentication accepted")
		}
	}
}
