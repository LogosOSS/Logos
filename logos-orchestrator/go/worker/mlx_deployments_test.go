package worker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
)

func mlxTestKey(_ context.Context, id int64) (string, error) {
	if id != 7 {
		return "", ErrOffline
	}
	return "fixture-key", nil
}

func TestMLXRelayWakesOnlyNativeWorkerAndCancelsPollOnDisconnect(t *testing.T) {
	var polls atomic.Int32
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		var input map[string]any
		err := json.NewDecoder(q.Body).Decode(&input)
		want := map[string]any{"kind": "worker", "wait_s": 25.0, "native_mlx": true, "version": "test-version"}
		if err != nil || !reflect.DeepEqual(input, want) || q.URL.Path != "/deployments/deployer/poll" || q.Header.Get("Authorization") != "Bearer fixture-key" {
			t.Errorf("wrong deployment poll %v %v", input, err)
		}
		if polls.Add(1) != 1 {
			t.Error("duplicate MLX poll")
			return
		}
		close(started)
		select {
		case <-q.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("poll outlived session")
		}
		close(stopped)
	}))
	defer server.Close()
	t.Setenv("LOGOS_WEBSERVICE_URL", server.URL)
	r := NewRegistry(time.Minute)
	r.MLXWorkerKey = mlxTestKey
	ctx, peer := coldPeer(t, r)
	defer peer.CloseNow()
	if err := wsjson.Write(ctx, peer, map[string]any{"type": "status", "runtime": map[string]string{"version_checksum": "test-version"}}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := wsjson.Write(ctx, peer, map[string]any{"type": "hello", "actions": []string{mlxAction}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, status := r.maintenanceOp(7, "step", "status", "")
	raw, err := json.Marshal(status["version_checksum"])
	if err != nil || string(raw) != `"test-version"` {
		t.Fatal(status, err)
	}
	peer.CloseNow()
	select {
	case <-stopped:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	_, status = r.maintenanceOp(7, "step", "status", "")
	if v, ok := status["version_checksum"]; !ok || v != nil || polls.Load() != 1 {
		t.Fatal(status, polls.Load())
	}
}

func TestMLXRelayReportsOnlyExplicitRefusal(t *testing.T) {
	for _, mode := range []string{"accepted", "refused", "lost", "failed"} {
		t.Run(mode, func(t *testing.T) {
			var reports atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
				if q.Method != http.MethodPost || q.Header.Get("Authorization") != "Bearer fixture-key" {
					t.Error("invalid request")
				}
				if q.URL.Path == "/deployments/deployer/poll" {
					w.Write([]byte(`{"orders":[{"kind":"core","id":"skip"},{"kind":"worker","tag":"1.0","id":"step"},{"kind":"worker","id":"next"}]}`))
					return
				}
				var report struct {
					Kind        string
					Deployments []struct{ ID, Rejected string }
				}
				err := json.NewDecoder(q.Body).Decode(&report)
				if q.URL.Path != "/deployments/deployer/report" || err != nil || report.Kind != "worker" || len(report.Deployments) != 1 || report.Deployments[0].ID != "step" || !strings.Contains(report.Deployments[0].Rejected, "left running") {
					t.Errorf("unexpected report %v", report)
				}
				reports.Add(1)
				w.Write([]byte(`{"acked":["step"]}`))
			}))
			defer server.Close()
			r := NewRegistry(time.Minute)
			ctx, peer := coldPeer(t, r)
			announceResident(t, ctx, peer, r)
			r.mu.Lock()
			s := r.sessions[7]
			s.actions[mlxAction] = true
			r.mu.Unlock()
			relay := mlxRelay{server.Client(), server.URL, r, s}
			done := make(chan error, 1)
			go func() { done <- relay.poll(ctx, "fixture-key", nil) }()
			var cmd operatorCommand
			if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != mlxAction || len(cmd.Params) != 0 {
				t.Fatal(cmd, err)
			}
			if mode == "lost" {
				peer.CloseNow()
			} else {
				msg := map[string]any{"type": "command_result", "cmd_id": cmd.ID, "success": mode != "failed", "result": map[string]bool{"ok": mode == "accepted"}}
				if err := wsjson.Write(ctx, peer, msg); err != nil {
					t.Fatal(err)
				}
			}
			err := <-done
			if (err != nil) != (mode == "lost" || mode == "failed") || (reports.Load() == 1) != (mode == "refused") {
				t.Fatal(err, reports.Load())
			}
		})
	}
}

func TestMLXRelayIgnoresUnrelatedOrders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		w.Write([]byte(`{"orders":[{"kind":"agent_worker","id":"other"},{"kind":"core","id":"core"}]}`))
	}))
	defer server.Close()
	m := mlxRelay{base: server.URL, client: server.Client()}
	if err := m.poll(t.Context(), "fixture-key", nil); err != nil {
		t.Fatal(err)
	}
}
