package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
