package main

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	if _, err = e.compose(ctx, pullTimeout(), tag, "pull", e.service); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("%s was not downloaded early: %s", ref, dockerTail(err, 4))
		return errors.New(dockerTail(err, 1))
	}
	// A successful pull can already have moved a live tag. Finish this
	// bounded inspection even on shutdown so we can restore the old name.
	pulled, err := imageID(context.WithoutCancel(ctx), ref)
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
	if _, err := e.compose(ctx, pullTimeout(), tag, "pull", e.service); err != nil {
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
	return nil
}

// Confirm that this exact image was downloaded early. Removing the temporary
// tag is best effort, but necessary for later cleanup by image ID on rollback.
func (c change) takeOverPrefetch(ctx context.Context) string {
	ref, id := c.stringValue("target_image_ref"), c.stringValue("target_image_id")
	short := strings.TrimPrefix(id, "sha256:")
	note := fmt.Sprintf("pulled %s (%s)", ref, short[:min(12, len(short))])
	name, _ := imageParts(ref)
	kept := name + ":prefetched"
	prefetched, err := imageID(ctx, kept)
	if err != nil {
		log.Printf("Could not check %s: %v", kept, err)
		return note
	}
	if prefetched != id {
		return note
	}
	if _, err := docker(ctx, queryTimeout, nil, "rmi", kept); err != nil {
		log.Printf("Could not remove %s: %v", kept, err)
	}
	return note + "; it was downloaded early"
}

func elapsed(stamp string) time.Duration {
	t, err := time.Parse(time.RFC3339Nano, stamp)
	if err != nil {
		return 0
	}
	return max(0, time.Since(t))
}
