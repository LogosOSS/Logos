package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

func cordonWaitReason(reply Record) string {
	reason := reply.stringValue("reason")
	switch reason {
	case "another_node_in_maintenance":
		holder := reply.stringValue("holder")
		if holder == "" {
			holder = "another node"
		}
		return holder + " is being replaced"
	case "calibrating":
		return "the node is calibrating"
	case "calibration_claimed":
		return "the node has a pending calibration claim"
	case "benchmark_reserved":
		return "a benchmark has reserved lanes on this node"
	case "maintenance_state_unknown":
		return "the orchestrator could not determine the maintenance state"
	case "":
		return "the orchestrator did not grant the cordon"
	default:
		return reason
	}
}

func (c change) beginCordon(reply Record, requests int) error {
	// A new grant replaces the previous model list even when the field is absent.
	raw, _ := reply["sole_replica_models"].([]any)
	models := make([]string, 0, len(raw))
	for _, model := range raw {
		if name, ok := model.(string); ok {
			models = append(models, name)
		}
	}
	c.Record["cordoned_at"] = utcNow()
	c.Record["drained_requests"] = requests
	c.Record["sole_replica_models"] = models
	note := "cordoned the node at the orchestrator"
	if len(models) > 0 {
		note += ". No other node serves " + strings.Join(models, ", ") + ", so requests for them wait until this node is back"
	}
	c.event(note)
	return c.save()
}

// A revoked lease clears cordoned_at. The request count survives in both
// record formats, including a count of zero while awaiting first telemetry.
func (c change) hadCordon() bool {
	return c.stringValue("cordoned_at") != "" || c.Record["drained_requests"] != nil
}

func (e engine) drain(ctx context.Context, c change) error {
	enabled := flagEnabled(setting("DRAIN_ENABLED", "false"))
	if !enabled || !maintenanceEnabled() {
		if c.hadCordon() {
			return c.finish("failed", "drain_unknown", "cannot confirm the earlier cordon with the current configuration. The running container was not touched.")
		}
		if !enabled {
			return c.advance("swapping", "")
		}
		return c.advance("swapping", "draining skipped because the orchestrator address or node key is missing or invalid")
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
	turnLimit := interval("TURN_TIMEOUT_S", 2*time.Hour, false)
	drainLimit := interval("DRAIN_TIMEOUT_S", 15*time.Minute, false)
	var progress progressLog
	for {
		reply, err := maintenance(ctx, "cordon", c, nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if !c.hadCordon() {
				return c.advance("swapping", "draining skipped: "+err.Error())
			}
			since := c.stringValue("cordoned_at")
			if since == "" {
				since = c.stringValue("drain_requested_at")
			}
			if !maintenanceRetryable(err) || elapsed(since) >= drainLimit {
				return c.finish("failed", "drain_unknown", "the orchestrator stopped answering after the cordon ("+err.Error()+"), so the node may still have requests running. The running container was not touched.")
			}
			if err := progress.update(c, "the orchestrator does not answer: "+err.Error()); err != nil {
				return err
			}
		} else if reply["status"] == "denied" {
			if c.stringValue("cordoned_at") != "" {
				c.Record["cordoned_at"] = nil
				c.Record["drain_requested_at"] = utcNow()
				c.event("the cordon was lost. Waiting for another maintenance slot")
				if err := c.save(); err != nil {
					return err
				}
			}
			why := cordonWaitReason(reply)
			if elapsed(c.stringValue("drain_requested_at")) >= turnLimit {
				return c.finish("failed", "drain_blocked", fmt.Sprintf("the node did not get its turn within %d s because %s. The running container was not touched.", int(turnLimit.Seconds()), why))
			}
			if err := progress.update(c, "waiting for a maintenance slot because "+why); err != nil {
				return err
			}
		} else if reply["status"] == "granted" {
			counts, _ := reply["in_flight"].(map[string]any)
			tracked, worker := nonnegativeCount(counts["orchestrator"]), nonnegativeCount(counts["worker"])
			// Requests already on the worker can be present in both counts.
			requests := max(tracked, worker)
			if c.stringValue("cordoned_at") == "" {
				if err := c.beginCordon(reply, requests); err != nil {
					return err
				}
			}
			if reply["drained"] == true {
				c.Record["drained_at"] = utcNow()
				c.Record["session_before"] = reply["session_id"]
				c.event(fmt.Sprintf("the node has drained after %d s", drainSeconds(c.Record)))
				return c.advance("swapping", "replacing the drained container")
			}
			running := activeRequests(tracked, worker)
			if elapsed(c.stringValue("cordoned_at")) >= drainLimit {
				return c.finish("failed", "drain_timeout", fmt.Sprintf("after %d s the node still had %s. The running container was not touched.", int(drainLimit.Seconds()), running))
			}
			if err := progress.update(c, "waiting for "+running); err != nil {
				return err
			}
		} else {
			if !c.hadCordon() {
				return c.advance("swapping", "draining skipped: unexpected cordon status")
			}
			return c.finish("failed", "drain_unknown", "the orchestrator returned an unexpected cordon status")
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}

func activeRequests(tracked, worker int) string {
	count := max(tracked, worker)
	noun := "requests"
	if count == 1 {
		noun = "request"
	}
	return fmt.Sprintf("%d active %s (%d tracked by the orchestrator, %d on the worker)", count, noun, tracked, worker)
}

func nonnegativeCount(n any) int {
	var result int
	switch x := n.(type) {
	case float64:
		result = int(x)
	case int:
		result = x
	case string:
		value, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0
		}
		result = value
	}
	return max(0, result)
}

// A restart can outlast the lease or the worker session. A status
// check renews the original lease without ever acquiring a new one.
func (c change) confirmDrain(ctx context.Context) bool {
	session := c.stringValue("session_before")
	reply, err := maintenance(ctx, "status", c, nil)
	return err == nil && session != "" && reply["status"] == "leased" &&
		reply["online"] == true && reply["first_status_received"] == true &&
		reply["drained"] == true && reply["session_id"] == session
}

func verifyReconnect(ctx context.Context, c change) error {
	if !maintenanceEnabled() || c.stringValue("cordoned_at") == "" || c.stringValue("cordon_released_at") != "" {
		return nil
	}
	limit := interval("RECONNECT_TIMEOUT_S", 5*time.Minute, false)
	until := time.Now().Add(limit)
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
		if !time.Now().Before(until) {
			return fmt.Errorf("the worker did not connect to the orchestrator within %d s", int(limit.Seconds()))
		}
		if err := waitContext(ctx, interval("POLL_INTERVAL_S", 5*time.Second, false)); err != nil {
			return err
		}
	}
}
