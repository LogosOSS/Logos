package main

import (
	"context"
	"encoding/json"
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

func (e engine) cleanDeployment(ctx context.Context, c change) {
	if e.kind == "agent_worker" || c.stringValue("failure") == "rollback_failed" {
		return
	}
	if e.kind == "worker" {
		current, err := inspectOne(ctx, e.container)
		if err != nil {
			return
		}
		for _, k := range []string{"stale_image_id", "target_image_id"} {
			id := c.stringValue(k)
			if id == "" || id == c.stringValue("previous_image_id") || (current != nil && id == current.Image) {
				continue
			}
			docker(ctx, queryTimeout, nil, "rmi", id)
		}
		return
	}
	if c.stringValue("outcome") != "succeeded" {
		return
	}
	docker(ctx, interval("PULL_TIMEOUT_S", 30*time.Minute, false), nil, "image", "prune", "-af")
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
				if _, err = docker(ctx, interval("PULL_TIMEOUT_S", 30*time.Minute, false), nil, "pull", ref); err != nil {
					log.Print(err)
				}
				break
			}
		}
	}
}

func (c change) beforeFinish(outcome string) {
	if filepath.Base(c.directory) != "deployments" {
		return
	}
	e := configuredEngine(false)
	if e.kind == "agent_worker" {
		return
	}
	if maintenanceEnabled() && c.stringValue("cordoned_at") != "" && c.stringValue("cordon_released_at") == "" {
		if _, err := maintenance(context.Background(), "release", c, nil); err != nil {
			log.Printf("Failed to release the cordon for deployment %s (%v). It will expire automatically.", c.stringValue("id"), err)
		}
		c.Record["cordon_released_at"] = utcNow()
	}
	if outcome == "succeeded" || outcome == "unchanged" {
		target := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
		path := c.stringValue("compose_file")
		if path == "" {
			if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
				log.Print(err)
			}
		} else if data, err := os.ReadFile(path); err != nil {
			log.Print(err)
		} else if err = atomicFile(target, data); err != nil {
			log.Print(err)
		}
	}
}

func (e *engine) deployPhase(ctx context.Context, c change) error {
	tag := c.stringValue("tag")
	switch c.stringValue("phase") {
	case "queued":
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
			for _, item := range items {
				ids = append(ids, item.ID)
			}
			c.Record["previous_container_ids"] = ids
			if e.kind == "core" {
				e.prepareCoreRollback(ctx, c, items)
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
		}
		return c.advance("pulling", "deploying tag "+tag)
	case "pulling":
		var err error
		if e.kind == "worker" {
			err = e.pullService(ctx, c)
		} else {
			_, err = e.compose(ctx, interval("PULL_TIMEOUT_S", 30*time.Minute, false), tag, "pull")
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
		return c.advance("draining", "pulled the images for "+tag)
	case "draining":
		if e.kind == "worker" {
			return e.drain(ctx, c)
		}
		return c.advance("swapping", "")
	case "swapping":
		if e.kind == "worker" {
			return c.swapContainer(ctx, *e)
		}
		if err := e.startProject(ctx, tag); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return c.failProject("swap_failed", err.Error())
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
				return c.failProject("verify_failed", err.Error())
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
			return c.rollback(ctx, *e, "previous_compose_file")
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
	for c.stringValue("phase") != "done" {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := e.deployPhase(ctx, c); err != nil {
			return err
		}
	}
	e.cleanDeployment(ctx, c)
	infoLog("Deployment %s: clean-up finished", c.stringValue("id"))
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
	n := c.attempts() + 1
	c.Record["attempts"] = n
	if n >= 3 {
		reason := fmt.Sprintf("the node manager failed %d times: %v", n, cause)
		if c.stringValue("phase") == "rolling_back" {
			err = c.finish("failed", "rollback_failed", reason)
		} else if c.stringValue("phase") == "swapping" || c.stringValue("phase") == "verifying" {
			if e.kind == "worker" {
				c.captureLogs(ctx, e)
				err = c.failOver("internal_error", reason)
			} else {
				err = c.failProject("internal_error", reason)
			}
		} else {
			err = c.finish("failed", "internal_error", reason)
		}
	} else {
		err = c.save()
	}
	if err != nil {
		log.Print(err)
	}
	if c.stringValue("phase") != "done" {
		waitContext(ctx, time.Duration(n)*10*time.Second)
	}
}

func runDaemon() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serveDaemon(ctx)
}

func serveDaemon(ctx context.Context) int {
	dir := filepath.Join(stateDirectory(), "deployments")
	if err := os.MkdirAll(dir, 0755); err != nil {
		log.Print(err)
		return 1
	}
	beat := func() error { return atomicFile(filepath.Join(stateDirectory(), "heartbeat"), []byte(utcNow()+"\n")) }
	if err := beat(); err != nil {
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
	e := configuredEngine(false)
	infoLog("node manager started on %s host for project %s", e.kind, e.project)
	if e.kind == "worker" && setting("NODE_KEY", "") != "" && setting("ORCHESTRATOR_URL", "") != "" && serviceURL("ORCHESTRATOR_URL", "") == "" {
		log.Print("Draining requires an HTTP or HTTPS address in NODE_MANAGER_ORCHESTRATOR_URL.")
	}
	dockerConfig := os.Getenv("DOCKER_CONFIG")
	if dockerConfig == "" {
		dockerConfig = "/root/.docker"
	}
	if raw, err := os.ReadFile(filepath.Join(dockerConfig, "config.json")); err == nil {
		var config struct{ Auths map[string]json.RawMessage }
		if json.Unmarshal(raw, &config) == nil {
			infoLog("Docker login file: %d registry login(s)", len(config.Auths))
		}
	}
	link := startLogosLink(ctx, e)
	for ctx.Err() == nil {
		reportFinished(ctx)
		records, err := listRecords(dir)
		if err != nil {
			log.Print(err)
			waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
			continue
		}
		pending := nextUnfinished(records)
		busy, err := processSelfUpdates(ctx, pending != nil)
		if err != nil {
			log.Print(err)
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
		waitContext(ctx, interval("LOOP_INTERVAL_S", 2*time.Second, false))
	}
	return 0
}
