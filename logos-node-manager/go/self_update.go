package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const helperName = "nm-self-update"
const backupPrefix = "nm-self-update-kept-"

func enqueueSelfUpdate(c change, e engine) error {
	if c.stringValue("outcome") != "succeeded" && c.stringValue("outcome") != "unchanged" {
		return nil
	}
	v := envFileValue(e.envFile, "NODE_MANAGER_SELF_UPDATE")
	if !flagEnabled(v) && !(v == "" && e.kind == "agent_worker") {
		return nil
	}
	dir := filepath.Join(stateDirectory(), "self-update")
	_, err := submitRecord(dir, newRecord(dir, c.stringValue("id"), c.stringValue("tag"), "deployment "+c.stringValue("id")))
	return err
}

func helperArgs(current *containerInfo, id string) []string {
	args := []string{"run", "-d", "--name", helperName, "--init", "--network", "none", "--read-only", "--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges:true", "--tmpfs", "/tmp:size=16m", "--volumes-from", current.ID}
	secret := regexp.MustCompile(`(KEY|PASSWORD|TOKEN|SECRET)$`)
	var names []string
	for _, entry := range os.Environ() {
		k, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(k, "NODE_MANAGER_") && !secret.MatchString(k) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	for _, k := range names {
		args = append(args, "-e", k)
	}
	return append(args, current.Image, "self-update-run", id)
}

func handOver(ctx context.Context, e engine, c change) error {
	me, err := inspectOne(ctx, e.container)
	if err != nil {
		return c.finish("failed", "internal_error", err.Error())
	}
	hostname, _ := os.Hostname()
	if me == nil || hostname == "" || !strings.HasPrefix(me.ID, hostname) || me.Config.Labels[projectLabel] != e.project || me.Config.Labels[serviceLabel] != e.service || me.Config.Image == "" || strings.HasPrefix(me.Config.Image, "sha256:") {
		return c.finish("failed", "not_eligible", "the current manager is not the expected Compose service and cannot be replaced")
	}
	if err = e.prepare(ctx, c); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if os.IsNotExist(err) {
			return c.finish("failed", "not_eligible", err.Error())
		}
		return c.finish("failed", "pull_failed", err.Error())
	}
	if err = e.pullService(ctx, c); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.finish("failed", "pull_failed", err.Error())
	}
	if me.Image == c.stringValue("target_image_id") {
		return c.finish("unchanged", "", "the manager already runs "+c.stringValue("target_image_ref"))
	}
	c.Record["previous_container_id"], c.Record["previous_image_id"], c.Record["previous_image_ref"] = me.ID, me.Image, me.Config.Image
	path := strings.TrimSpace(me.Config.Labels[composeLabel])
	if !strings.Contains(path, ",") && fileExists(path) {
		c.Record["rollback_compose_file"] = path
	}
	c.Record["handed_over_at"] = utcNow()
	if err = c.advance("handed_over", "the helper has the swap to "+c.stringValue("target_image_ref")); err != nil {
		return err
	}
	helper, err := inspectOne(ctx, helperName)
	if err == nil && helper != nil {
		if helper.State.Running {
			return c.finish("failed", "helper_failed", "another helper is running")
		}
		_, err = docker(ctx, queryTimeout, nil, "rm", "-f", helperName)
	}
	if err == nil {
		_, err = docker(ctx, time.Minute, nil, helperArgs(me, c.stringValue("id"))...)
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.finish("failed", "helper_failed", "the helper could not be started: "+err.Error())
	}
	return nil
}

func adoptHelper(ctx context.Context, e engine, c change) error {
	current, err := inspectOne(ctx, e.container)
	if err != nil {
		return c.finish("failed", "internal_error", err.Error())
	}
	rollingBack := c.stringValue("phase") == "rolling_back"
	if current != nil && current.Image == c.stringValue("target_image_id") {
		if rollingBack {
			return c.finish("failed", "rollback_failed", "the helper ended during rollback and the new manager still runs")
		}
		c.Record["previous_kept"] = true
		id := c.stringValue("id")
		name := backupPrefix + id
		docker(ctx, queryTimeout, nil, "rm", "-f", name)
		_, err := docker(ctx, queryTimeout, nil, "create", "--pull", "never", "--name", name, "--label", "io.logos.self-update-kept="+id, c.stringValue("previous_image_id"))
		note := "the new manager runs after the helper exited before recording its checks. The previous image stays on the host"
		if err != nil {
			note += ". The backup could not be pinned: " + err.Error()
		}
		return c.finish("succeeded", "", note)
	}
	if current != nil && current.Image == c.stringValue("previous_image_id") {
		if rollingBack {
			return c.finish("rolled_back", "verify_failed", "the previous manager runs again")
		}
		return c.finish("failed", "helper_failed", "the helper exited before replacing the previous manager")
	}
	return c.finish("failed", "internal_error", "the helper exited and Docker reports neither the previous nor the selected manager image")
}

func watchHelper(ctx context.Context, e engine, c change) (bool, error) {
	late := elapsed(c.stringValue("handed_over_at")) >= time.Hour
	helper, err := inspectOne(ctx, helperName)
	if err != nil || (helper != nil && helper.State.Running) {
		if !late {
			return true, nil
		}
		if err == nil {
			docker(ctx, queryTimeout, nil, "rm", "-f", helperName)
		}
		return false, c.finish("failed", "timed_out", "the helper did not finish in one hour")
	}
	// The helper owns the file until its process exits.
	latest, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil {
		return true, err
	}
	if latest != nil && latest.stringValue("phase") != "done" {
		if err = adoptHelper(ctx, e, change{c.directory, latest}); err != nil {
			return false, err
		}
	}
	docker(ctx, queryTimeout, nil, "rm", "-f", helperName)
	return false, nil
}

func removePreviousImage(ctx context.Context, r Record) {
	id := r.stringValue("previous_image_id")
	if id == "" || id == r.stringValue("target_image_id") {
		return
	}
	name, _ := imageParts(r.stringValue("previous_image_ref"))
	if ref := r.stringValue("previous_image_ref"); name != "" && !strings.HasPrefix(ref, "sha256:") {
		if current, _ := imageID(ctx, name+":previous"); current == id {
			docker(ctx, queryTimeout, nil, "rmi", name+":previous")
		}
	}
	docker(ctx, queryTimeout, nil, "rmi", id)
}

func cleanSelfUpdates(ctx context.Context, e engine, dir string, records []Record) error {
	pending := false
	for _, r := range records {
		if r.stringValue("phase") == "done" && r["cleaned_up"] != true {
			pending = true
			break
		}
	}
	if !pending {
		return nil
	}
	helper, err := inspectOne(ctx, helperName)
	if err != nil || helper != nil && helper.State.Running {
		return err
	}
	if helper != nil {
		docker(ctx, queryTimeout, nil, "rm", "-f", helperName)
	}
	for i, r := range records {
		if r.stringValue("phase") != "done" || r["cleaned_up"] == true {
			continue
		}
		r["cleaned_up"] = true
		if err := saveRecord(dir, r); err != nil {
			return err
		}
		switch r.stringValue("outcome") {
		case "succeeded":
			if r["previous_kept"] == true {
				continue
			}
			removePreviousImage(ctx, r)
			for _, old := range records[:i] {
				if old["previous_kept"] != true {
					continue
				}
				docker(ctx, queryTimeout, nil, "rm", "-f", backupPrefix+old.stringValue("id"))
				removePreviousImage(ctx, old)
				if id, err := imageID(ctx, old.stringValue("previous_image_id")); err == nil && id == "" {
					old["previous_kept"] = false
					if err = saveRecord(dir, old); err != nil {
						return err
					}
				}
			}
		case "rolled_back":
			if id := r.stringValue("target_image_id"); id != "" {
				docker(ctx, queryTimeout, nil, "rmi", id)
			}
		}
	}
	me, err := inspectOne(ctx, e.container)
	if err != nil {
		return err
	}
	var inUse []string
	if me != nil {
		inUse = strings.Split(me.Config.Labels[composeLabel], ",")
	}
	pruneRecords(dir, records, 10, inUse)
	return nil
}

// An in-flight helper has sole ownership of the swap and blocks application deployments.
func processSelfUpdates(ctx context.Context, pending bool) (bool, error) {
	dir := filepath.Join(stateDirectory(), "self-update")
	records, err := listRecords(dir)
	if err != nil {
		return false, err
	}
	e := configuredEngine(true)
	for i, r := range records {
		phase := r.stringValue("phase")
		if phase == "done" {
			continue
		}
		c := change{dir, r}
		if phase != "queued" {
			return watchHelper(ctx, e, c)
		}
		if pending {
			return false, nil
		}
		if r["started_at"] == nil {
			r["started_at"] = utcNow()
		}
		for j := len(records) - 1; j > i; j-- {
			later := records[j]
			if later.stringValue("phase") == "queued" {
				return false, c.finish("unchanged", "", fmt.Sprintf("the newer request %s for tag %s replaces this one", later.stringValue("id"), later.stringValue("tag")))
			}
		}
		if err = handOver(ctx, e, c); err != nil && ctx.Err() == nil {
			log.Print(err)
			c.Record["attempts"] = c.attempts() + 1
			if c.attempts() >= 3 {
				return false, c.finish("failed", "internal_error", err.Error())
			}
			return false, c.save()
		}
		return c.stringValue("phase") == "handed_over", err
	}
	return false, cleanSelfUpdates(ctx, e, dir, records)
}
