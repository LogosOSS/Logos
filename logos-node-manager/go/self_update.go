package main

import (
	"context"
	"errors"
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

func automaticSelfUpdates(e engine) bool {
	value := envFileValue(e.envFile, "NODE_MANAGER_SELF_UPDATE")
	return flagEnabled(value) || value == "" && e.kind == "agent_worker"
}

func logSelfUpdateMode(e engine) {
	if automaticSelfUpdates(e) {
		infoLog("The manager updates itself after each deployment that went well")
	} else {
		infoLog("The manager updates itself only on request")
	}
}

func enqueueSelfUpdate(c change, e engine) error {
	if c.stringValue("phase") != "done" || (c.stringValue("outcome") != "succeeded" && c.stringValue("outcome") != "unchanged") {
		return nil
	}
	if !automaticSelfUpdates(e) {
		return nil
	}
	dir := filepath.Join(stateDirectory(), "self-update")
	_, err := submitRecord(dir, newRecord(dir, c.stringValue("id"), c.stringValue("tag"), "deployment "+c.stringValue("id")))
	return err
}

func helperArgs(current *containerInfo, id string) []string {
	args := []string{
		"run", "-d", "--name", helperName, "--init", "--network", "none", "--read-only",
		"--cap-drop", "ALL", "--cap-add", "DAC_OVERRIDE", "--security-opt", "no-new-privileges:true",
		"--tmpfs", "/tmp:size=16m", "--volumes-from", current.ID,
	}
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

// Only the Compose service that started this manager can replace it.
func managerMismatch(e engine, me *containerInfo, hostname string) string {
	switch {
	case me == nil:
		return "there is no container " + e.container
	case hostname == "" || !strings.HasPrefix(me.ID, hostname):
		return "this manager cannot replace a different container"
	}
	project, service := me.Config.Labels[projectLabel], me.Config.Labels[serviceLabel]
	if project != e.project || service != e.service {
		if project == "" {
			project = "nothing"
		}
		if service == "" {
			service = "nothing"
		}
		return fmt.Sprintf("the container was not made by Compose as the service %s of project %s (it says %s and %s)", e.service, e.project, project, service)
	}
	if me.Config.Image == "" || strings.HasPrefix(me.Config.Image, "sha256:") {
		return "the manager was made from an image ID and has no image name for rollback"
	}
	return ""
}

// A single file can be reused for rollback. Multiple Compose overlays cannot
// be represented by the record's rollback_compose_file field.
func managerRollbackFile(paths string) string {
	file := ""
	for _, part := range strings.Split(paths, ",") {
		path := strings.TrimSpace(part)
		if path == "" {
			continue
		}
		if file != "" || !fileExists(path) {
			return ""
		}
		file = path
	}
	return file
}

func handOver(ctx context.Context, e engine, c change, hostname string) error {
	me, err := inspectOne(ctx, e.container)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return c.finish("failed", "internal_error", "the container of the manager cannot be read: "+err.Error())
	}
	if issue := managerMismatch(e, me, hostname); issue != "" {
		return c.finish("failed", "not_eligible", issue+". Nothing on the host was touched.")
	}
	c.Record["compose_file"], c.Record["compose_sha256"] = "", ""
	if err = e.prepare(ctx, c); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errManagerComposeMissing) {
			return c.finish("failed", "not_eligible", err.Error()+". Nothing on the host was touched.")
		}
		return c.finish("failed", "pull_failed", err.Error()+". Nothing on the host was touched.")
	}
	err = e.pullService(ctx, c)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return c.finish("failed", "pull_failed", err.Error()+". The manager was not touched.")
	}
	if me.Image == c.stringValue("target_image_id") {
		return c.finish("unchanged", "", "the manager already runs "+c.stringValue("target_image_ref"))
	}
	c.Record["previous_container_id"], c.Record["previous_image_id"], c.Record["previous_image_ref"] = me.ID, me.Image, me.Config.Image
	c.Record["rollback_compose_file"] = managerRollbackFile(me.Config.Labels[composeLabel])
	c.Record["handed_over_at"] = utcNow()
	if err = c.advance("handed_over", "the helper has the swap to "+c.stringValue("target_image_ref")); err != nil {
		return err
	}
	return launchHelper(ctx, c, me)
}

func launchHelper(ctx context.Context, c change, me *containerInfo) error {
	helper, err := inspectOne(ctx, helperName)
	if err == nil && helper != nil {
		if helper.State.Running {
			return c.finish("failed", "helper_failed", "another helper is running. The manager was not touched.")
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
		return c.finish("failed", "helper_failed", "the helper could not be started: "+err.Error()+". The manager was not touched.")
	}
	return nil
}

func helperExit(ctx context.Context, helper *containerInfo) string {
	if helper == nil {
		return "the helper container is gone"
	}
	ended := fmt.Sprintf("the helper ended with exit code %d", helper.State.ExitCode)
	if logs, _ := docker(ctx, queryTimeout, nil, "logs", "--tail", "10", helperName); logs != "" {
		tail := []rune(logs)
		ended += ": " + string(tail[max(0, len(tail)-500):])
	}
	return ended
}

func keepManagerBackup(ctx context.Context, c change) string {
	c.Record["previous_kept"] = true
	id := c.stringValue("id")
	name := backupPrefix + id
	image := c.stringValue("previous_image_id")
	if image == "" {
		return "but there is no previous image ID to pin"
	}
	docker(ctx, queryTimeout, nil, "rm", "-f", name)
	_, err := docker(ctx, queryTimeout, nil, "create", "--pull", "never", "--name", name, "--label", "io.logos.self-update-kept="+id, image)
	if err != nil {
		return "but an image prune can remove it (" + dockerTail(err, 4) + ")"
	}
	return "held by the container " + name
}

func adoptHelper(ctx context.Context, e engine, c change, helper *containerInfo) error {
	ended := helperExit(ctx, helper)
	current, err := inspectOne(ctx, e.container)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return c.finish("failed", "internal_error", ended+". The manager could not be read afterwards: "+err.Error())
	}
	rollingBack := c.stringValue("phase") == "rolling_back"
	if current != nil && current.Image == c.stringValue("target_image_id") {
		if rollingBack {
			return c.finish("failed", "rollback_failed", ended+". The rollback did not finish and the new manager still runs.")
		}
		backup := keepManagerBackup(ctx, c)
		note := "now running " + c.stringValue("target_image_ref") + "; " + ended + " before recording the checks. " +
			"The previous image stays on the host, " + backup
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return c.finish("succeeded", "", note)
	}
	if current != nil && current.Image == c.stringValue("previous_image_id") {
		if rollingBack {
			return c.finish("rolled_back", "verify_failed", ended+". The previous manager runs again.")
		}
		return c.finish("failed", "helper_failed", ended+". The previous manager still runs.")
	}
	return c.finish("failed", "internal_error", ended+". Docker reports neither the old nor the new manager image.")
}

func expireHelper(ctx context.Context, c change, inspection error) (bool, error) {
	note := "the helper did not finish in one hour"
	if inspection != nil {
		note += " and could not be inspected: " + inspection.Error()
	} else {
		if _, err := docker(ctx, queryTimeout, nil, "rm", "-f", helperName); err != nil {
			// A helper still running can replace the manager. Do not start a second swap.
			return true, err
		}
		note += " and was removed"
	}
	// The helper may have persisted its outcome between inspection and removal.
	latest, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil {
		return true, err
	}
	if latest == nil || latest["phase"] == "done" {
		return false, nil
	}
	c.Record = latest
	return false, c.finish("failed", "timed_out", note)
}

func watchHelper(ctx context.Context, e engine, c change) (bool, error) {
	late := elapsed(c.stringValue("handed_over_at")) >= time.Hour
	helper, err := inspectOne(ctx, helperName)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if err != nil || helper != nil && helper.State.Running {
		if !late {
			return true, nil
		}
		return expireHelper(ctx, c, err)
	}
	// The helper owns the file until its process exits.
	latest, err := loadRecord(c.directory, c.stringValue("id"))
	if err != nil {
		return true, err
	}
	if latest != nil && latest.stringValue("phase") != "done" {
		if err = adoptHelper(ctx, e, change{c.directory, latest}, helper); err != nil {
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

func releaseManagerBackups(ctx context.Context, dir string, older []Record) error {
	for _, old := range older {
		if old["previous_kept"] != true {
			continue
		}
		docker(ctx, queryTimeout, nil, "rm", "-f", backupPrefix+old.stringValue("id"))
		removePreviousImage(ctx, old)
		if previous := old.stringValue("previous_image_id"); previous != "" {
			if id, err := imageID(ctx, previous); err != nil || id != "" {
				continue
			}
		}
		old["previous_kept"] = false
		if err := saveRecord(dir, old); err != nil {
			return err
		}
	}
	return nil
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
			if err := releaseManagerBackups(ctx, dir, records[:i]); err != nil {
				return err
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

func recordHandoverError(c change, cause error) error {
	log.Print(cause)
	c.Record["attempts"] = c.attempts() + 1
	if c.attempts() >= 3 {
		return c.finish("failed", "internal_error", fmt.Sprintf("the manager failed %d times: %v", c.attempts(), cause))
	}
	return c.save()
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
				note := fmt.Sprintf("the request %s for tag %s is newer and replaces this one", later.stringValue("id"), later.stringValue("tag"))
				return false, c.finish("unchanged", "", note)
			}
		}
		hostname, _ := os.Hostname()
		if err = handOver(ctx, e, c, hostname); err != nil && ctx.Err() == nil {
			return false, recordHandoverError(c, err)
		}
		return c.stringValue("phase") == "handed_over", err
	}
	return false, cleanSelfUpdates(ctx, e, dir, records)
}
