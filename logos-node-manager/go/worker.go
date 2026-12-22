package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func (e engine) prefetch(ctx context.Context, tag string) error {
	if e.kind != "worker" {
		return nil
	}
	file := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	if flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) && fileExists(file) {
		e.activeFile = file
	}
	ref, err := e.imageReference(ctx, tag)
	if err != nil {
		return err
	}
	previous, err := imageID(ctx, ref)
	if err != nil {
		return err
	}
	if _, err = e.compose(ctx, interval("PULL_TIMEOUT_S", 30*time.Minute, false), tag, "pull", e.service); err != nil {
		return err
	}
	pulled, err := imageID(ctx, ref)
	if err != nil {
		return err
	}
	if pulled == "" {
		return fmt.Errorf("image %s is missing after its pull", ref)
	}
	if pulled == previous {
		return nil
	}
	name, _ := imageParts(ref)
	kept := name + ":prefetched"
	prior, err := imageID(ctx, kept)
	if err == nil && prior != "" && prior != previous && prior != pulled {
		docker(ctx, queryTimeout, nil, "rmi", kept)
	}
	if err == nil {
		_, err = docker(ctx, queryTimeout, nil, "tag", pulled, kept)
	}
	var restoreErr error
	if previous == "" {
		_, restoreErr = docker(context.WithoutCancel(ctx), queryTimeout, nil, "rmi", ref)
	} else {
		_, restoreErr = docker(context.WithoutCancel(ctx), queryTimeout, nil, "tag", previous, ref)
	}
	if err != nil {
		return err
	}
	return restoreErr
}

func fileExists(path string) bool { f, err := os.Stat(path); return err == nil && f.Mode().IsRegular() }

func (e engine) pullService(ctx context.Context, c change) error {
	tag := c.stringValue("tag")
	if _, err := e.compose(ctx, interval("PULL_TIMEOUT_S", 30*time.Minute, false), tag, "pull", e.service); err != nil {
		return err
	}
	ref, err := e.imageReference(ctx, tag)
	if err != nil {
		return err
	}
	id, err := imageID(ctx, ref)
	if err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("image %s is missing after its pull", ref)
	}
	c.Record["target_image_ref"], c.Record["target_image_id"] = ref, id
	if !e.self {
		name, _ := imageParts(ref)
		if prefetched, _ := imageID(ctx, name+":prefetched"); prefetched == id {
			docker(ctx, queryTimeout, nil, "rmi", name+":prefetched")
		}
	}
	return nil
}

func elapsed(stamp string) time.Duration {
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return 0
	}
	return max(0, time.Since(t))
}

func (e engine) drain(ctx context.Context, c change) error {
	if !flagEnabled(setting("DRAIN_ENABLED", "false")) || !maintenanceEnabled() {
		return c.advance("swapping", "")
	}
	current, _ := inspectOne(ctx, e.container)
	output, _ := e.compose(ctx, time.Minute, c.stringValue("tag"), "config", "--hash", e.service)
	parts := strings.Fields(output)
	if len(parts) == 2 && parts[0] == e.service && current != nil && current.State.Running && current.Image == c.stringValue("target_image_id") && current.Config.Labels["com.docker.compose.config-hash"] == parts[1] {
		return c.finish("unchanged", "", "the container already runs "+current.Config.Image)
	}
	if c.stringValue("drain_requested_at") == "" {
		c.Record["drain_requested_at"] = utcNow()
		if err := c.save(); err != nil {
			return err
		}
	}
	var progress progressLog
	for {
		reply, err := maintenance(ctx, "cordon", c, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if c.stringValue("cordoned_at") == "" {
				return c.advance("swapping", "draining skipped: "+err.Error())
			}
			if !maintenanceRetryable(err) || elapsed(c.stringValue("cordoned_at")) >= interval("DRAIN_TIMEOUT_S", 15*time.Minute, false) {
				return c.finish("failed", "drain_unknown", "the orchestrator stopped answering after the cordon: "+err.Error())
			}
			if err := progress.update(c, "the orchestrator does not answer: "+err.Error()); err != nil {
				return err
			}
		} else if reply["status"] == "denied" {
			if c.stringValue("cordoned_at") != "" {
				c.Record["cordoned_at"] = nil
				c.Record["drain_requested_at"] = utcNow()
				c.event("the cordon was lost; waiting for the turn of the node again")
				if err := c.save(); err != nil {
					return err
				}
			}
			if elapsed(c.stringValue("drain_requested_at")) >= interval("TURN_TIMEOUT_S", 2*time.Hour, false) {
				return c.finish("failed", "drain_blocked", fmt.Sprint("timed out waiting for the cordon: ", reply["reason"]))
			}
			if err := progress.update(c, fmt.Sprint("waiting for the node to get its turn: ", reply["reason"])); err != nil {
				return err
			}
		} else if reply["status"] == "granted" {
			if c.stringValue("cordoned_at") == "" {
				c.Record["cordoned_at"] = utcNow()
				counts, _ := reply["in_flight"].(map[string]any)
				c.Record["drained_requests"] = max(nonnegativeCount(counts["orchestrator"]), nonnegativeCount(counts["worker"]))
				if models, ok := reply["sole_replica_models"].([]any); ok {
					c.Record["sole_replica_models"] = models
				}
				c.event("cordoned the node at the orchestrator")
				if err := c.save(); err != nil {
					return err
				}
			}
			if reply["drained"] == true {
				c.Record["drained_at"] = utcNow()
				c.Record["session_before"] = reply["session_id"]
				return c.advance("swapping", "the node has drained; replacing the container")
			}
			if elapsed(c.stringValue("cordoned_at")) >= interval("DRAIN_TIMEOUT_S", 15*time.Minute, false) {
				return c.finish("failed", "drain_timeout", "the node did not drain before its timeout")
			}
			counts, _ := reply["in_flight"].(map[string]any)
			n := max(nonnegativeCount(counts["worker"]), nonnegativeCount(counts["orchestrator"]))
			if err := progress.update(c, fmt.Sprintf("waiting for the node to drain: %d request(s) running", n)); err != nil {
				return err
			}
		} else {
			if c.stringValue("cordoned_at") == "" {
				return c.advance("swapping", "draining skipped: unexpected cordon status")
			}
			return c.finish("failed", "drain_unknown", "the orchestrator returned an unexpected cordon status")
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}

func nonnegativeCount(n any) int {
	var result int
	switch x := n.(type) {
	case float64:
		result = int(x)
	case int:
		result = x
	case string:
		fmt.Sscan(x, &result)
	}
	return max(0, result)
}

func verifyReconnect(ctx context.Context, c change) error {
	if !maintenanceEnabled() || c.stringValue("cordoned_at") == "" || c.stringValue("cordon_released_at") != "" {
		return nil
	}
	until := time.Now().Add(interval("RECONNECT_TIMEOUT_S", 5*time.Minute, false))
	for {
		reply, err := maintenance(ctx, "status", c, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.event("the connection of the worker to the orchestrator was not checked: " + err.Error())
			return nil
		}
		session, _ := reply["session_id"].(string)
		if reply["online"] == true && reply["first_status_received"] == true && session != c.stringValue("session_before") {
			c.event("the worker is connected to the orchestrator")
			return nil
		}
		if time.Now().After(until) {
			return fmt.Errorf("the worker did not reconnect to the orchestrator in time")
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}
