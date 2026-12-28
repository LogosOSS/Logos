package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

const laneCountsProtocol = "logos-counts-v1"

const nodeAPI = "/logosdb/providers/logosnode/"

type bridgeConfig struct {
	AllowedMediaDomains                    []string
	URL, Key, WorkerID                     string
	AllowInsecureHTTP                      bool
	Capabilities, Configured               []string
	Heartbeat, Refresh, Metrics, Reconnect time.Duration
}

type inferenceLane struct {
	release             func()
	Port                int
	InferenceEndpoint   string
	AllowedMediaDomains []string
}

type workerEngine interface {
	Command(context.Context, string, map[string]any) (any, error)
	Acquire(context.Context, string) (inferenceLane, error)
	Release(string)
	Hello(context.Context) map[string]any
	Runtime(context.Context) (map[string]any, error)
}

type bridge struct {
	trace        bool
	cfg          bridgeConfig
	engine       workerEngine
	client       *http.Client
	localHFToken string
	orderMu      sync.Mutex
	workerTail   chan struct{}
	laneTails    map[string]chan struct{}
	lifecycle    sync.WaitGroup
}

func newBridge(cfg bridgeConfig, engine workerEngine) *bridge {
	return &bridge{trace: tracingEnabled(), cfg: cfg, engine: engine, client: &http.Client{Transport: &http.Transport{MaxIdleConns: 100, MaxIdleConnsPerHost: 20, IdleConnTimeout: 5 * time.Second, ResponseHeaderTimeout: time.Hour, DialContext: dialLane}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, localHFToken: os.Getenv("HF_TOKEN"), laneTails: map[string]chan struct{}{}}
}

func (cfg bridgeConfig) corePost(ctx context.Context, action string, fields map[string]any) (map[string]any, int, error) {
	u, err := url.Parse(strings.TrimRight(cfg.URL, "/"))
	if err != nil || u.Host == "" || (u.Scheme != "https" && !(cfg.AllowInsecureHTTP && u.Scheme == "http")) || cfg.Key == "" {
		return nil, 0, errors.New("Logos requires a configured URL and worker key")
	}
	body := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		body[k] = v
	}
	body["shared_key"] = cfg.Key
	data, err := json.Marshal(body)
	if err != nil {
		return nil, 0, err
	}
	u.Path = strings.TrimRight(u.Path, "/") + nodeAPI + action
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(data))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("Logos %s was unavailable: %w", action, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, response.StatusCode, fmt.Errorf("Logos %s returned HTTP %d", action, response.StatusCode)
	}
	var result map[string]any
	decoder := json.NewDecoder(response.Body)
	decoder.UseNumber()
	if err = decoder.Decode(&result); err != nil && err != io.EOF {
		return nil, response.StatusCode, fmt.Errorf("invalid %s response: %w", action, err)
	}
	return result, response.StatusCode, nil
}

func (b *bridge) authenticate(ctx context.Context) (string, string, error) {
	fields := b.engine.Hello(ctx)
	caps, configured := fields["capabilities_models"], fields["configured_models"]
	if caps == nil {
		caps = b.cfg.Capabilities
	}
	if configured == nil {
		configured = b.cfg.Configured
	}
	reply, _, err := b.cfg.corePost(ctx, "auth", map[string]any{"capabilities_models": caps, "configured_models": configured})
	if err != nil {
		return "", "", err
	}
	id, _ := reply["worker_id"].(string)
	if id == "" {
		id = b.cfg.WorkerID
		if id == "" {
			id = "worker"
		}
	}
	token, _ := reply["hf_token"].(string)
	if strings.TrimSpace(token) == "" {
		token = b.localHFToken
	}
	if token == "" {
		os.Unsetenv("HF_TOKEN")
	} else {
		os.Setenv("HF_TOKEN", token)
	}
	raw, _ := reply["ws_url"].(string)
	base, err := url.Parse(b.cfg.URL)
	if err != nil {
		return "", "", err
	}
	if strings.TrimSpace(raw) == "" {
		session, _ := reply["session_token"].(string)
		if session == "" {
			return "", "", errors.New("Logos auth response missing session token")
		}
		u := url.URL{Scheme: "ws", Host: base.Host, Path: nodeAPI + "session", RawQuery: url.Values{"token": {session}}.Encode()}
		raw = u.String()
	}
	target, err := url.Parse(raw)
	if err != nil || target.Host == "" || (target.Scheme != "ws" && target.Scheme != "wss") {
		return "", "", errors.New("unusable Logos session URL")
	}
	if base.Scheme == "https" {
		target.Scheme = "wss"
	}
	return target.String(), id, nil
}

type workerSession struct {
	connectedAt          string
	lastSent             atomic.Pointer[time.Time]
	lastKeys, lastStatus []byte
	lastMetadata         []byte
	lastRuntime          map[string]any
	b                    *bridge
	id                   string
	conn                 *websocket.Conn
	ctx                  context.Context
	stop                 context.CancelFunc
	mu                   sync.Mutex
	commands             map[string]*inflightCommand
	requests             sync.WaitGroup
}
type inflightCommand struct{ cancel context.CancelFunc }

func (s *workerSession) send(frame map[string]any) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	// The websocket client serializes concurrent writers and applies socket
	// backpressure. Cancelling one inference must not close the shared socket.
	err = s.conn.Write(s.ctx, websocket.MessageText, data)
	if err != nil {
		s.stop()
	}
	return err
}

func (b *bridge) Run(ctx context.Context) error {
	defer b.client.CloseIdleConnections()
	defer b.lifecycle.Wait()
	for ctx.Err() == nil {
		if err := b.runSession(ctx); err != nil && ctx.Err() == nil {
			log.Print("Logos worker session interrupted: ", err)
		}
		delay := b.cfg.Reconnect
		if delay < time.Second {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}

func (b *bridge) runSession(parent context.Context) error {
	raw, id, err := b.authenticate(parent)
	if err != nil {
		return err
	}
	dialCtx, cancelDial := context.WithTimeout(parent, 15*time.Second)
	conn, _, err := websocket.Dial(dialCtx, raw, &websocket.DialOptions{Subprotocols: []string{laneCountsProtocol}})
	cancelDial()
	if err != nil {
		return errors.New("could not connect to authenticated Logos WebSocket")
	}
	conn.SetReadLimit(-1)
	ctx, cancel := context.WithCancel(parent)
	s := &workerSession{connectedAt: time.Now().UTC().Format(time.RFC3339Nano), b: b, id: id, conn: conn, ctx: ctx, stop: cancel, commands: map[string]*inflightCommand{}}
	defer func() { cancel(); conn.CloseNow(); s.requests.Wait() }()
	hello := maps.Clone(b.engine.Hello(ctx))
	if hello == nil {
		hello = map[string]any{}
	}
	hello["type"], hello["worker_id"] = "hello", id
	if err = s.send(hello); err != nil {
		return err
	}
	startEvents := s.events()
	var revision, countRevision uint64
	var changed <-chan struct{}
	if observer, ok := b.engine.(statusObserver); ok {
		revision, countRevision, _, changed = observer.BridgeStatus()
	}
	if err = s.statusLoopStart(); err != nil {
		return err
	}
	s.startTelemetry(startEvents)
	s.requests.Go(func() { s.statusUpdates(revision, countRevision, changed) })
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return err
		}
		var command struct {
			Type   string
			ID     string `json:"cmd_id"`
			Action string
			Params map[string]any
		}
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.UseNumber()
		if decoder.Decode(&command) != nil {
			continue
		}
		if command.Type == "ping" {
			if err = s.send(map[string]any{"type": "pong"}); err != nil {
				return err
			}
			continue
		}
		action, id := strings.TrimSpace(command.Action), strings.TrimSpace(command.ID)
		if command.Type != "command" || action == "" || id == "" {
			continue
		}
		s.dispatch(parent, id, action, command.Params)
	}
}

// The lane may generate for hours. Limit inactivity separately for reads and
// writes so a healthy long-running stream outlives each individual timeout.
type laneConn struct{ net.Conn }

func (c laneConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(time.Hour))
	return c.Conn.Read(p)
}
func (c laneConn) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(5 * time.Minute))
	return c.Conn.Write(p)
}
func dialLane(ctx context.Context, network, address string) (net.Conn, error) {
	dial := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dial.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	return laneConn{conn}, nil
}

func (s *workerSession) runtime(ctx context.Context) (map[string]any, error) {
	original, err := s.b.engine.Runtime(ctx)
	if err != nil {
		return nil, err
	}
	r := maps.Clone(original)
	if r == nil {
		r = map[string]any{}
	}
	r["worker_id"] = s.id
	var last any
	if stamp := s.lastSent.Load(); stamp != nil {
		last = stamp.Format(time.RFC3339Nano)
	}
	r["transport"] = map[string]any{"connected": true, "worker_id": s.id, "last_connected_at": s.connectedAt, "last_status_sent_at": last, "consecutive_failures": 0}
	return r, nil
}
