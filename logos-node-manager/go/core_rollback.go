package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"path/filepath"
	"strings"
	"time"
)

const noCoreRollback = "The core could not roll back automatically: some services may run the new version and some the old one. " +
	"Fix the cause and deploy again, or restore a backup."

const rollbackTag = "node-manager-rollback"

// Tag the images by ID before pulling anything that can move their tags.
// The tag shared by most containers is a candidate for an in-place rollback.
func keepCoreImages(ctx context.Context, items []containerInfo) (string, error) {
	tagged := map[string]string{}
	counts := map[string]int{}
	var tags []string
	for _, item := range items {
		name, tag := imageParts(item.Config.Image)
		if name == "" || item.Image == "" {
			continue
		}
		if tag != "" {
			if counts[tag] == 0 {
				tags = append(tags, tag)
			}
			counts[tag]++
		}
		if tagged[name] == item.Image {
			continue
		}
		if tagged[name] != "" {
			log.Printf("different images running for %s, retaining the last image", name)
		}
		if _, err := docker(ctx, queryTimeout, nil, "tag", item.Image, name+":"+rollbackTag); err != nil {
			return "", fmt.Errorf("the image %s could not be kept for a rollback: %w", item.Config.Image, err)
		}
		tagged[name] = item.Image
	}
	if len(tagged) == 0 {
		return "", errors.New("no running project images could be identified")
	}
	if counts[rollbackTag] > 0 {
		return "", nil
	}
	// Ties go to the first tag seen in the container list.
	var previous string
	for _, tag := range tags {
		if counts[tag] > counts[previous] {
			previous = tag
		}
	}
	return previous, nil
}

// Managers that predate the .current copy still have their last successful
// release in the deployment history. An empty path denotes the host file.
func (e engine) previousCoreCompose(c change) (string, error) {
	if file := c.stringValue("previous_compose_file"); file != "" {
		return file, nil
	}
	current := filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
	if fileExists(current) {
		return current, nil
	}
	if !flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) {
		return "", nil
	}
	records, err := listRecords(c.directory)
	if err != nil {
		return "", err
	}
	for i := len(records) - 1; i >= 0; i-- {
		r := records[i]
		outcome := r.stringValue("outcome")
		if r.stringValue("id") == c.stringValue("id") || (outcome != "succeeded" && outcome != "unchanged") {
			continue
		}
		file := r.stringValue("compose_file")
		if file == "" || fileExists(file) {
			return file, nil
		}
		break
	}
	return "", errors.New("the compose file that ran is unknown")
}

func (e engine) prepareCoreRollback(ctx context.Context, c change, items []containerInfo) {
	c.Record["rollback_images_kept"] = false
	if len(items) == 0 {
		return
	}
	tag, err := keepCoreImages(ctx, items)
	if err == nil {
		var file string
		file, err = e.previousCoreCompose(c)
		if err == nil {
			c.Record["rollback_images_kept"] = true
			c.Record["previous_tag"], c.Record["previous_compose_file"] = tag, file
			return
		}
	}
	c.event("automatic rollback unavailable: " + err.Error())
}

func (e engine) projectImages(ctx context.Context, tag string) (map[string]string, error) {
	raw, err := e.compose(ctx, time.Minute, tag, "config", "--images")
	if err != nil {
		return nil, err
	}
	images := map[string]string{}
	for _, ref := range strings.Fields(raw) {
		name, _ := imageParts(ref)
		if _, ok := images[name]; ok {
			continue
		}
		id, err := imageID(ctx, ref)
		if err != nil {
			return nil, err
		}
		if id == "" {
			return nil, fmt.Errorf("image %s is unavailable", ref)
		}
		images[name] = id
	}
	return images, nil
}

// Reusing the release tag lets Compose leave unaffected services alone.
// A mutable tag may now point elsewhere, so compare every image first.
func (e engine) coreRollbackTag(ctx context.Context, previous string) string {
	if previous == "" || previous == rollbackTag {
		return rollbackTag
	}
	kept, err := e.projectImages(ctx, rollbackTag)
	if err == nil && len(kept) > 0 {
		release, err := e.projectImages(ctx, previous)
		if err == nil && maps.Equal(release, kept) {
			return previous
		}
	}
	return rollbackTag
}

func (e engine) failProject(c change, kind, reason string) error {
	if c.Record["rollback_images_kept"] != true {
		note := "Automatic rollback is unavailable."
		if e.kind == "core" {
			note = noCoreRollback
		}
		return c.finish("failed", kind, reason+". "+note)
	}
	c.Record["failure"], c.Record["message"] = kind, reason
	return c.advance("rolling_back", reason+"; restoring the previous release")
}

func (e engine) rollbackCore(ctx context.Context, c change) error {
	reason := strings.TrimRight(c.stringValue("message"), ".")
	if reason == "" {
		reason = "the deployment failed"
	}
	if c.Record["rollback_images_kept"] != true {
		return c.finish("failed", "rollback_failed", reason+". No previous images were retained. "+noCoreRollback)
	}
	e.activeFile = c.stringValue("previous_compose_file")
	if e.activeFile != "" && !fileExists(e.activeFile) {
		return c.finish("failed", "rollback_failed", reason+". The compose file that ran before is gone: "+e.activeFile+". "+noCoreRollback)
	}
	previous := c.stringValue("previous_tag")
	tag := e.coreRollbackTag(ctx, previous)
	err := e.startProject(ctx, c, tag)
	if err == nil {
		err = e.verifyProject(ctx, c)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if observationFailed(err) {
		return err
	}
	if err != nil {
		return c.finish("failed", "rollback_failed", reason+". The rollback failed too: "+err.Error()+". "+noCoreRollback)
	}
	version := "the version that ran before"
	if previous != "" {
		version = "tag " + previous
	}
	return c.finish("rolled_back", c.stringValue("failure"), reason+". Rolled back to "+version+".")
}
