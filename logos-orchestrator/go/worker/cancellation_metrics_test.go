package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coder/websocket/wsjson"
	"github.com/prometheus/client_golang/prometheus"
)

func waitForCancellation(t *testing.T, ctx context.Context, reg *prometheus.Registry, want string) {
	t.Helper()
	for {
		families, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, family := range families {
			if family.GetName() != "logos_worker_cancellations_total" {
				continue
			}
			for _, metric := range family.Metric {
				for _, label := range metric.Label {
					if label.GetName() == "result" && label.GetValue() == want {
						if metric.GetCounter().GetValue() != 1 {
							t.Fatal("duplicate cancellation", want)
						}
						return
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("missing cancellation metric", want)
		case <-time.After(time.Millisecond):
		}
	}
}

func TestCancellationOutcomesAndNoRecursiveCommand(t *testing.T) {
	r := NewRegistry(time.Minute)
	reg := prometheus.NewRegistry()
	r.RegisterSchedulerMetrics(reg)
	ctx, peer := coldPeer(t, r)
	read := func(action string) string {
		t.Helper()
		var cmd struct {
			ID     string `json:"cmd_id"`
			Action string `json:"action"`
		}
		if err := wsjson.Read(ctx, peer, &cmd); err != nil || cmd.Action != action || cmd.ID == "" {
			t.Fatal("expected", action, "got", cmd, err)
		}
		return cmd.ID
	}
	send := func(frame any) {
		t.Helper()
		if err := wsjson.Write(ctx, peer, frame); err != nil {
			t.Fatal(err)
		}
	}
	announce := func(name string, actions []string) {
		t.Helper()
		send(map[string]any{"type": "hello", "worker_id": name, "actions": actions})
		for {
			if snap, err := r.Snapshot(7); err == nil && snap.Worker == name {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("missing hello", name)
			case <-time.After(time.Millisecond):
			}
		}
	}
	interrupt := func(action string) {
		t.Helper()
		request, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			if action == "infer_stream" {
				done <- r.Stream(request, 7, action, nil, time.Second, func([]byte) error { return nil })
			} else {
				_, err := r.Command(request, 7, action, nil)
				done <- err
			}
		}()
		read(action)
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatal(action, err)
		}
	}
	announce("first", []string{})
	interrupt("infer_stream")
	waitForCancellation(t, ctx, reg, "unsupported")
	interrupt("get_runtime")
	announce("second", []string{"cancel_command"})
	// Both the unsupported command and a cancelled cancellation must leave
	// the next command as the first frame on this same connection.
	interrupt("cancel_command")
	interrupt("infer_stream")
	id := read("cancel_command")
	send(map[string]any{"type": "command_result", "cmd_id": id, "success": true, "result": map[string]bool{"cancelled": true}})
	waitForCancellation(t, ctx, reg, "aborted")
}
