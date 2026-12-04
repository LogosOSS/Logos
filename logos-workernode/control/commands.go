package main

import (
	"context"
	"strings"
)

// Capture preceding commands on the receive goroutine to preserve wire order.
// Operations on unrelated lanes can progress concurrently. An all-lanes
// operation joins the previous tails and becomes the barrier for later writes.
func (b *bridge) predecessors(action string, p map[string]any) ([]chan struct{}, func()) {
	var target string
	switch action {
	case "apply_lanes":
		target = "*"
	case "add_lane":
		target, _ = p["lane_id"].(string)
		if target == "" {
			target, _ = p["model"].(string)
		}
	case "delete_lane", "sleep_lane", "wake_lane", "reconfigure_lane", "check_nightly_gpu_budget", "release_nightly_gpu_budget":
		target, _ = p["lane_id"].(string)
	default:
		return nil, func() {}
	}
	target = strings.NewReplacer("/", "_", ":", "_").Replace(strings.TrimSpace(target))
	if target == "" {
		target = "*"
	}
	b.orderMu.Lock()
	dependencies := []chan struct{}{}
	if b.workerTail != nil {
		dependencies = append(dependencies, b.workerTail)
	}
	done := make(chan struct{})
	if target == "*" {
		for _, tail := range b.laneTails {
			dependencies = append(dependencies, tail)
		}
		clear(b.laneTails)
		b.workerTail = done
	} else {
		if prev := b.laneTails[target]; prev != nil {
			dependencies = append(dependencies, prev)
		}
		b.laneTails[target] = done
	}
	b.orderMu.Unlock()
	return dependencies, func() {
		b.orderMu.Lock()
		close(done)
		if b.workerTail == done {
			b.workerTail = nil
		}
		if b.laneTails[target] == done {
			delete(b.laneTails, target)
		}
		b.orderMu.Unlock()
	}
}

func (s *workerSession) dispatch(parent context.Context, id, action string, p map[string]any) {
	if action == "cancel_command" {
		target, _ := p["target_cmd_id"].(string)
		target = strings.TrimSpace(target)
		s.mu.Lock()
		command := s.commands[target]
		if command != nil {
			command.cancel()
		}
		s.mu.Unlock()
		_ = s.send(map[string]any{"type": "command_result", "cmd_id": id, "success": true, "result": map[string]any{"target_cmd_id": target, "cancelled": command != nil}})
		return
	}
	if action == "infer" || action == "infer_stream" {
		ctx, cancel := context.WithCancel(s.ctx)
		active := &inflightCommand{cancel}
		s.mu.Lock()
		s.commands[id] = active
		s.mu.Unlock()
		s.requests.Go(func() {
			defer func() {
				cancel()
				s.mu.Lock()
				if s.commands[id] == active {
					delete(s.commands, id)
				}
				s.mu.Unlock()
			}()
			s.infer(ctx, id, action == "infer_stream", p)
		})
		return
	}
	deps, finish := s.b.predecessors(action, p)
	// A temporary disconnect must not interrupt a queued or ongoing lifecycle
	// change. An unload already in progress releases the child before shutdown.
	s.b.lifecycle.Go(func() {
		defer finish()
		for _, earlier := range deps {
			select {
			case <-parent.Done():
				return
			case <-earlier:
			}
		}
		ctx := parent
		if action == "delete_lane" {
			ctx = context.WithoutCancel(parent)
		}
		var result any
		var err error
		if action == "get_runtime" {
			result, err = s.runtime(ctx)
		} else {
			result, err = s.b.engine.Command(ctx, action, p)
		}
		if s.ctx.Err() == nil {
			s.commandReply(id, result, err)
		}
	})
}

func (s *workerSession) commandReply(id string, result any, err error) {
	message := map[string]any{"type": "command_result", "cmd_id": id, "success": err == nil}
	if err != nil {
		message["error"] = err.Error()
		if reason, ok := err.(interface{ ReasonCode() string }); ok {
			message["reason_code"] = reason.ReasonCode()
		}
	} else {
		message["result"] = result
	}
	if observer, ok := s.b.engine.(statusObserver); ok {
		revision, _, _, _ := observer.BridgeStatus()
		message["lifecycle_revision"] = revision
	}
	_ = s.send(message)
}

func stringField(data map[string]any, k string) string { v, _ := data[k].(string); return v }
