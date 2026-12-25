package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type change struct {
	directory string
	Record
}

func (c change) save() error {
	return saveRecord(c.directory, c.Record)
}

func (c change) event(message string) {
	events, _ := c.Record["events"].([]any)
	events = append(events, map[string]string{"at": utcNow(), "phase": c.stringValue("phase"), "note": message})
	c.Record["events"] = events[max(0, len(events)-60):]
}

type progressLog struct {
	note string
	at   time.Time
}

func (p *progressLog) update(c change, note string) error {
	if p.note == note || (!p.at.IsZero() && time.Since(p.at) < 30*time.Second) {
		return nil
	}
	p.note, p.at = note, time.Now()
	c.event(note)
	return c.save()
}

func (c change) advance(phase, note string) error {
	c.Record["phase"] = phase
	c.Record["attempts"] = 0
	c.event(note)
	return c.save()
}

func (c change) finish(outcome, failure, note string) error {
	e := configuredEngine(false)
	deployment := filepath.Base(c.directory) == "deployments" && e.kind != "agent_worker"
	if deployment {
		if successfulOutcome(outcome) {
			if err := e.stageBundlePublication(c); err != nil {
				return fmt.Errorf("%w: %w", errSavingSuccess, err)
			}
		}
		c.releaseCordon()
	}
	c.Record["outcome"] = outcome
	if failure == "" {
		c.Record["failure"] = nil
	} else {
		c.Record["failure"] = failure
	}
	c.Record["message"] = note
	c.Record["finished_at"] = utcNow()
	c.Record["phase"] = "done"
	c.event(outcome + ": " + note)
	// The rename can succeed even when the directory sync fails.
	// Delivery re-reads the record and only reports a published outcome.
	err := c.save()
	queueFinishedReport(c)
	if deployment && successfulOutcome(outcome) && storageFailure(err) {
		return fmt.Errorf("%w: %w", errSavingSuccess, err)
	}
	if err != nil || !deployment {
		return err
	}
	return e.publishPendingBundle(c.directory)
}

func (c change) failOver(kind, reason string) error {
	if c.stringValue("previous_image_id") == "" {
		return c.finish("failed", kind, reason+". There is no previous version to restore.")
	}
	c.Record["failure"] = kind
	c.Record["message"] = reason
	return c.advance("rolling_back", reason+"; restoring "+c.stringValue("previous_image_ref"))
}

func (c change) attempts() int {
	switch n := c.Record["attempts"].(type) {
	case int:
		return n
	case float64:
		return int(n)
	}
	return 0
}

func (c change) keepPrevious(ctx context.Context, e engine) error {
	previous, ref := c.stringValue("previous_image_id"), c.stringValue("previous_image_ref")
	if previous == "" || previous == c.stringValue("target_image_id") || ref == "" || strings.HasPrefix(ref, "sha256:") {
		return nil
	}
	name, _ := imageParts(ref)
	ref = name + ":previous"
	held, err := imageID(ctx, ref)
	if err != nil || held == previous {
		return err
	}
	if held != "" && !e.self {
		c.Record["stale_image_id"] = held
		if err := c.save(); err != nil {
			return err
		}
	}
	_, err = docker(ctx, queryTimeout, nil, "tag", previous, ref)
	return err
}

func (c change) swapContainer(ctx context.Context, e engine) error {
	oldID, target := c.stringValue("previous_container_id"), c.stringValue("target_image_id")
	// Check the lease before the container identity: the status call can take
	// long enough for an interrupted Compose operation to finish meanwhile.
	confirmed := !e.resumeDrainedSwap || c.confirmDrain(ctx)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	current, err := inspectOne(ctx, e.container)
	if err != nil {
		return err
	}
	if current != nil && oldID != "" && current.ID != oldID && current.Image == target {
		c.Record["new_container_id"] = current.ID
		return c.advance("verifying", "the container was already replaced")
	}
	if e.resumeDrainedSwap && current != nil && (current.ID != oldID || current.State.Running && !confirmed) {
		return c.finish("failed", "drain_unknown", "Could not confirm the previous drain or worker identity after restart. The worker was not replaced.")
	}
	if err := c.keepPrevious(ctx, e); err != nil {
		return err
	}
	args := []string{"up", "-d", "--no-deps"}
	if e.self {
		args = append(args, "--pull", "never")
	}
	_, swapErr := e.compose(ctx, interval("SWAP_TIMEOUT_S", 5*time.Minute, false), c.stringValue("tag"), append(args, e.service)...)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	after, err := inspectOne(ctx, e.container)
	if err != nil {
		return err
	}
	if swapErr != nil {
		if after != nil && after.ID == oldID && after.State.Running {
			subject := "container"
			if e.self {
				subject = "manager"
			}
			return c.finish("failed", "swap_failed", swapErr.Error()+". The previous "+subject+" is still running.")
		}
		c.captureLogs(ctx, e)
		return c.failOver("swap_failed", swapErr.Error())
	}
	if after == nil {
		return c.failOver("swap_failed", "there is no container after docker compose up")
	}
	if after.ID == oldID {
		if e.self {
			return c.finish("failed", "swap_failed", "Compose did not replace the previous manager")
		}
		if after.Image == target && c.Record["previous_running"] == true {
			return c.finish("unchanged", "", "the container already runs "+c.stringValue("target_image_ref"))
		}
	}
	c.Record["new_container_id"] = after.ID
	return c.advance("verifying", "started container "+after.ID)
}

// Limit the persisted log and its status report by characters so the first
// retained character is never a fragment of a UTF-8 sequence.
func failureLogTail(logs string) string {
	tail := []rune(logs)
	return string(tail[max(0, len(tail)-6000):])
}

func (c change) captureLogs(ctx context.Context, e engine) {
	if e.self {
		return
	}
	logs, _ := docker(ctx, queryTimeout, nil, "logs", "--tail", "40", e.container)
	c.Record["failure_logs"] = failureLogTail(logs)
}

func (c change) unconfirmedWorkerSwap() bool {
	return c.hadCordon() && c.stringValue("new_container_id") == ""
}

// Failed inspections do not prove that Compose replaced the worker. Before
// a forced rollback, identify the container again, including after a restart.
func (c change) rollbackWorker(ctx context.Context, e engine) error {
	if c.stringValue("failure") == "internal_error" && c.unconfirmedWorkerSwap() {
		current, err := inspectOne(ctx, e.container)
		if err != nil {
			return err
		}
		if current != nil {
			original := current.ID == c.stringValue("previous_container_id")
			if original && current.State.Running || !original && current.Image != c.stringValue("target_image_id") {
				return c.finish("failed", "drain_unknown", c.stringValue("message")+". No replacement could be confirmed. The existing worker was left in place.")
			}
			if !original {
				c.captureLogs(ctx, e)
			}
		}
	}
	return c.rollback(ctx, e, "previous_compose_file")
}

func (c change) rollback(ctx context.Context, e engine, fileKey string) error {
	err := e.restore(ctx, c.Record, fileKey)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if observationFailed(err) {
		return err
	}
	if err != nil {
		return c.rollbackFailed(e, err)
	}
	return c.finish("rolled_back", c.stringValue("failure"), c.stringValue("message")+". Rolled back to "+c.stringValue("previous_image_ref")+".")
}

func (c change) rollbackFailed(e engine, err error) error {
	note := c.stringValue("message") + ". The rollback failed too: " + err.Error()
	if e.self {
		note += ". Both images stay on the host."
	}
	return c.finish("failed", "rollback_failed", note)
}

func (c change) helperStep(ctx context.Context, e engine) error {
	switch c.stringValue("phase") {
	case "handed_over":
		return c.advance("swapping", "the helper has the swap")
	case "swapping":
		if err := checkRecordedBundle(e.activeFile); err != nil {
			return err
		}
		return c.swapContainer(ctx, e)
	case "verifying":
		err := verifyContainer(ctx, e, c.stringValue("target_image_id"), interval("SELF_VERIFY_TIMEOUT_S", 3*time.Minute, false))
		if observationFailed(err) {
			return err
		}
		if err != nil {
			return c.failOver("verify_failed", err.Error())
		}
		return c.finish("succeeded", "", "now running "+c.stringValue("target_image_ref"))
	case "rolling_back":
		return c.rollback(ctx, e, "rollback_compose_file")
	default:
		return c.finish("failed", "helper_failed", "the update was not handed over to the helper")
	}
}

func (c change) helperError(e engine, cause error) error {
	c.Record["attempts"] = c.attempts() + 1
	if c.attempts() < 3 {
		if err := c.save(); err != nil {
			return err
		}
		time.Sleep(5 * time.Second)
		return nil
	}
	err := fmt.Errorf("the helper failed %d times: %w", c.attempts(), cause)
	switch c.stringValue("phase") {
	case "swapping", "verifying":
		return c.failOver("internal_error", err.Error())
	case "rolling_back":
		return c.rollbackFailed(e, err)
	default:
		return c.finish("failed", "internal_error", err.Error())
	}
}

func runSelfUpdate(id string) int {
	directory := filepath.Join(stateDirectory(), "self-update")
	record, err := loadRecord(directory, id)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if record == nil {
		fmt.Fprintf(os.Stderr, "error: there is no self-update %s\n", id)
		return 3
	}
	c := change{directory, record}
	ctx := context.Background()
	e := configuredEngine(true)
	e.activeFile = c.stringValue("compose_file")
	for c.stringValue("phase") != "done" {
		if err = c.helperStep(ctx, e); err == nil {
			continue
		}
		log.Print(err)
		if err = c.helperError(e, err); err != nil {
			log.Print(err)
			return 1
		}
	}
	kind := ""
	if f := c.stringValue("failure"); f != "" {
		kind = " (" + f + ")"
	}
	fmt.Printf("Self-update %s: %s%s\n", id, c.stringValue("outcome"), kind)
	if msg := c.stringValue("message"); msg != "" {
		fmt.Println(msg)
	}
	switch c.stringValue("outcome") {
	case "succeeded", "unchanged":
		return 0
	case "rolled_back":
		return 10
	case "failed":
		return 11
	}
	return 1
}
