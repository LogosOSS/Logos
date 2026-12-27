package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

func infoLog(format string, args ...any) {
	switch strings.ToUpper(setting("LOG_LEVEL", "INFO")) {
	case "DEBUG", "INFO":
		log.Printf(format, args...)
	}
}

func atomicFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".manager-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), path)
}

func pruneRecords(dir string, records []Record, keep int, inUse []string) {
	var finished []Record
	for _, r := range records {
		if r.stringValue("phase") == "done" {
			finished = append(finished, r)
		}
	}
	for _, r := range finished[:max(0, len(finished)-keep)] {
		id := r.stringValue("id")
		if validateID(id) != nil {
			continue
		}
		name := id
		if filepath.Base(dir) == "self-update" {
			if r["cleaned_up"] != true || r["previous_kept"] == true {
				continue
			}
			name = "self-" + id
		}
		bundle := filepath.Join(stateDirectory(), "compose", name)
		protected := false
		for _, p := range inUse {
			if strings.HasPrefix(strings.TrimSpace(p), bundle+string(os.PathSeparator)) {
				protected = true
				break
			}
		}
		if !protected {
			if err := os.Remove(filepath.Join(dir, id+".json")); err == nil {
				os.RemoveAll(bundle)
			}
		}
	}
}

func (e engine) cleanWorkerImages(ctx context.Context, c change) {
	order := c.stringValue("id")
	current, err := inspectOne(ctx, e.container)
	if err != nil {
		log.Printf("Deployment %s: clean-up failed while inspecting the container: %v", order, err)
		return
	}
	// A redeployed release can be both the old previous tag and the rejected image.
	candidates := []string{c.stringValue("stale_image_id"), c.stringValue("target_image_id")}
	var removed []string
	for _, id := range slices.Compact(candidates) {
		if id == "" || id == c.stringValue("previous_image_id") || (current != nil && id == current.Image) {
			continue
		}
		short := clipText(strings.TrimPrefix(id, "sha256:"), 12)
		if _, err := docker(ctx, queryTimeout, nil, "rmi", id); err != nil {
			log.Printf("Deployment %s: clean-up failed to remove %s: %v", order, short, err)
			continue
		}
		removed = append(removed, short)
	}
	summary := "nothing removed"
	if len(removed) > 0 {
		summary = "removed " + strings.Join(removed, ", ")
	}
	infoLog("Deployment %s: clean-up finished, %s", order, summary)
}

func (e engine) cleanDeployment(ctx context.Context, c change) {
	if e.kind == "agent_worker" {
		return
	}
	if c.stringValue("failure") == "rollback_failed" {
		infoLog("Deployment %s: keeping all images after failed rollback", c.stringValue("id"))
		return
	}
	if e.kind == "worker" {
		e.cleanWorkerImages(ctx, c)
		return
	}
	if c.stringValue("outcome") != "succeeded" {
		return
	}
	if _, err := docker(ctx, pullTimeout(), nil, "image", "prune", "-af"); err != nil {
		log.Printf("Deployment %s: unused images were not removed: %v", c.stringValue("id"), err)
	}
	items, err := e.containers(ctx)
	if err != nil {
		return
	}
	for _, item := range items {
		if !item.State.Running || item.Config.Labels[serviceLabel] != "logos-agent" {
			continue
		}
		for _, value := range item.Config.Env {
			if ref, ok := strings.CutPrefix(value, "LOGOS_AGENT_WORKSPACE_IMAGE="); ok && ref != "" {
				if _, err = docker(ctx, pullTimeout(), nil, "pull", ref); err != nil {
					log.Print(err)
				}
				break
			}
		}
	}
}

func (c change) releaseCordon() {
	if maintenanceEnabled() && c.stringValue("cordoned_at") != "" && c.stringValue("cordon_released_at") == "" {
		if _, err := maintenance(context.Background(), "release", c, nil); err != nil {
			log.Printf("Failed to release the cordon for deployment %s (%v). It will expire automatically.", c.stringValue("id"), err)
		}
		c.Record["cordon_released_at"] = utcNow()
	}
}

func (e *engine) deployPhase(ctx context.Context, c change) error {
	tag := c.stringValue("tag")
	switch c.stringValue("phase") {
	case "queued":
		note := "deploying tag " + tag
		if e.kind == "worker" {
			item, err := inspectOne(ctx, e.container)
			if err != nil {
				return err
			}
			if item != nil {
				c.Record["previous_container_id"], c.Record["previous_running"] = item.ID, item.State.Running
				c.Record["previous_image_id"], c.Record["previous_image_ref"] = item.Image, item.Config.Image
			}
		} else {
			items, err := e.containers(ctx)
			if err != nil {
				return err
			}
			ids := make([]string, 0, len(items))
			running := 0
			for _, item := range items {
				ids = append(ids, item.ID)
				if item.State.Running {
					running++
				}
			}
			c.Record["previous_container_ids"] = ids
			if e.kind == "core" {
				note = fmt.Sprintf("%d of %d container(s) run now; deploying tag %s", running, len(items), tag)
				e.prepareCoreRollback(ctx, c, items)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		return c.advance("pulling", note)
	case "pulling":
		var err error
		note := "pulled the images for " + tag
		if e.kind == "worker" {
			err = e.pullService(ctx, c)
			if err == nil {
				note = c.takeOverPrefetch(ctx)
			}
		} else {
			_, err = e.compose(ctx, pullTimeout(), tag, "pull")
			if err == nil {
				err = e.checkBindSources(ctx, tag)
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return c.finish("failed", "pull_failed", err.Error()+". The running containers were not touched.")
		}
		return c.advance("draining", note)
	case "draining":
		if e.kind == "worker" {
			return e.drain(ctx, c)
		}
		return c.advance("swapping", "")
	case "swapping":
		if e.kind == "worker" {
			return c.swapContainer(ctx, *e)
		}
		if err := e.startProject(ctx, c, tag); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return e.failProject(c, "swap_failed", err.Error())
		}
		return c.advance("verifying", "checking services for "+tag)
	case "verifying":
		if e.kind == "worker" {
			err := verifyContainer(ctx, *e, c.stringValue("target_image_id"), interval("VERIFY_TIMEOUT_S", 10*time.Minute, false))
			if err == nil {
				err = verifyReconnect(ctx, c)
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if observationFailed(err) {
				return err
			}
			if err != nil {
				c.captureLogs(ctx, *e)
				return c.failOver("verify_failed", err.Error())
			}
		} else {
			if err := e.verifyProject(ctx, c); err != nil {
				if observationFailed(err) {
					return err
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return e.failProject(c, "verify_failed", err.Error())
			}
			before := previousIDs(c)
			if len(before) > 0 {
				now, err := e.containers(ctx)
				if err != nil {
					return err
				}
				after := make([]string, 0, len(now))
				for _, item := range now {
					after = append(after, item.ID)
				}
				// Comparing the sets must preserve the recorded inspection order.
				before = slices.Clone(before)
				slices.Sort(before)
				slices.Sort(after)
				if slices.Equal(before, after) {
					return c.finish("unchanged", "", "every service already runs this version")
				}
			}
		}
		return c.finish("succeeded", "", "now running tag "+tag)
	case "rolling_back":
		if e.kind == "core" {
			return e.rollbackCore(ctx, c)
		}
		if e.kind == "worker" {
			return c.rollbackWorker(ctx, *e)
		}
		return c.finish("failed", "rollback_failed", "this host requires manual recovery")
	default:
		return fmt.Errorf("unknown deployment phase %s", c.stringValue("phase"))
	}
}

func (e engine) deploy(ctx context.Context, c change) error {
	if c.Record["started_at"] == nil {
		c.Record["started_at"] = utcNow()
	}
	if err := e.prepare(ctx, c); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.Record["compose_settled"] == true || (c.stringValue("phase") != "queued" && c.stringValue("phase") != "pulling") {
			return err
		}
		return c.finish("failed", "pull_failed", err.Error()+". Nothing on the host was touched.")
	}
	e.resumeDrainedSwap = e.kind == "worker" && c.stringValue("phase") == "swapping" && c.hadCordon()
	for c.stringValue("phase") != "done" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.deployPhase(ctx, c); err != nil {
			return err
		}
	}
	e.cleanDeployment(ctx, c)
	if e.kind != "worker" {
		infoLog("Deployment %s: clean-up finished", c.stringValue("id"))
	}
	records, err := listRecords(c.directory)
	if err == nil {
		pruneRecords(c.directory, records, 30, nil)
	}
	return enqueueSelfUpdate(c, e)
}

func recordError(ctx context.Context, c change, e engine, cause error) {
	log.Printf("deployment %s: %v", c.stringValue("id"), cause)
	latest, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil || latest == nil {
		return
	}
	c.Record = latest
	if c.stringValue("phase") == "done" {
		return
	}
	// A write failure does not invalidate a successful health check.
	// Re-enter the saved phase without consuming a verification retry.
	if errors.Is(cause, errSavingSuccess) {
		waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
		return
	}
	n := c.attempts() + 1
	c.Record["attempts"] = n
	if n >= 3 {
		err = c.giveUp(ctx, e, fmt.Sprintf("the node manager failed %d times: %v", n, cause))
	} else {
		err = c.save()
	}
	if err != nil {
		// A failed save can leave the old phase eligible for another pass.
		log.Print(err)
	} else if c.stringValue("phase") == "done" || c.attempts() == 0 {
		// A persisted switch to rollback starts a fresh attempt budget.
		return
	}
	waitContext(ctx, time.Duration(n)*10*time.Second)
}

func (c change) giveUp(ctx context.Context, e engine, reason string) error {
	switch c.stringValue("phase") {
	case "rolling_back":
		reason = "The rollback failed too: " + reason
		if original := c.stringValue("message"); original != "" {
			reason = strings.TrimRight(original, ".") + ". " + reason
		}
		return c.finish("failed", "rollback_failed", reason)
	case "swapping", "verifying":
		if e.kind == "worker" {
			if !c.unconfirmedWorkerSwap() {
				c.captureLogs(ctx, e)
			}
			return c.failOver("internal_error", reason)
		}
		return e.failProject(c, "internal_error", reason)
	default:
		return c.finish("failed", "internal_error", reason)
	}
}

func runDaemon() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveDaemon(ctx)
}

// Keep reporting accepted orders during a read-only restart. Do not fetch
// orders, start downloads or touch containers until a heartbeat is durable.
func waitForHeartbeat(ctx context.Context, e engine, beat func() error) error {
	err := beat()
	if err == nil {
		return nil
	}
	link := newLogosLink(e)
	if link == nil {
		return err
	}
	log.Printf("Deployment paused while the state directory is unavailable: %v", err)
	reporting, stop := context.WithCancel(ctx)
	link.storagePaused = true
	link.workers.Go(func() { link.reporter(reporting) })
	defer link.join()
	defer stop()
	for waitContext(ctx, 5*time.Second) == nil {
		if beat() == nil {
			return nil
		}
	}
	return ctx.Err()
}

func serveDaemon(ctx context.Context) int {
	dir := filepath.Join(stateDirectory(), "deployments")
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Print(err)
		return 1
	}
	beat := func() error { return atomicFile(filepath.Join(stateDirectory(), "heartbeat"), []byte(utcNow()+"\n")) }
	e := configuredEngine(false)
	if err := waitForHeartbeat(ctx, e, beat); err != nil {
		if ctx.Err() != nil {
			return 0
		}
		log.Print(err)
		return 1
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for waitContext(ctx, 5*time.Second) == nil {
			if err := beat(); err != nil {
				log.Print(err)
			}
		}
	}()
	defer wg.Wait()
	versionsPending := logStartup(e)
	if e.kind == "worker" && setting("NODE_KEY", "") != "" && setting("ORCHESTRATOR_URL", "") != "" && serviceURL("ORCHESTRATOR_URL", "") == "" {
		log.Print("Draining requires an HTTP or HTTPS address in NODE_MANAGER_ORCHESTRATOR_URL.")
	}
	link := startLogosLink(ctx, e)
	if link != nil {
		defer link.join()
	}
	for ctx.Err() == nil {
		reportFinished(ctx)
		if err := e.publishPendingBundle(dir); err != nil {
			log.Printf("Cannot update the last successful Compose file: %v", err)
			waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
			continue
		}
		records, err := listRecords(dir)
		if err != nil {
			log.Print(err)
			waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
			continue
		}
		pending := nextUnfinished(records)
		restore, restoreErr := pendingPrefetchRestore(e)
		busy, err := processSelfUpdates(ctx, pending != nil || restore != nil || restoreErr != nil)
		if err != nil {
			log.Print(err)
		}
		if !busy && restore != nil {
			restoreErr = restore.resume(ctx, e)
		}
		if restoreErr != nil {
			log.Printf("Cannot restore the tag after an early download: %v", restoreErr)
			waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
			continue
		}
		if !busy && pending != nil {
			infoLog("Processing deployment %s (tag %s, phase %s)", pending.stringValue("id"), pending.stringValue("tag"), pending.stringValue("phase"))
			c := change{dir, pending}
			if err := e.deploy(ctx, c); err != nil && ctx.Err() == nil {
				recordError(ctx, c, e, err)
			}
			continue
		}
		if !busy && link != nil && link.prefetch(ctx, e) {
			continue
		}
		// A manager resuming a handover must leave Docker to the helper.
		// Query versions once, on the first idle pass, without delaying work.
		if versionsPending && !busy && err == nil {
			versionsPending = false
			wg.Go(func() { infoLog("Docker: %s", dockerVersions(ctx)) })
		}
		waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
	}
	return 0
}
