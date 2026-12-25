package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

func (e *engine) usePrefetchBundle() {
	file := e.currentBundle()
	if flagEnabled(envFileValue(e.envFile, "NODE_MANAGER_COMPOSE_FROM_TAG")) && fileExists(file) {
		e.activeFile = file
	}
}

func (e engine) prefetch(ctx context.Context, tag string) error {
	if e.kind != "worker" {
		return nil
	}
	e.usePrefetchBundle()
	ref, err := e.imageReference(ctx, tag)
	if err != nil {
		return err
	}
	previous, err := imageID(ctx, ref)
	if err != nil {
		return err
	}
	_, pullErr := e.compose(ctx, pullTimeout(), tag, "pull", e.service)
	if pullErr != nil && ctx.Err() == nil {
		log.Printf("%s was not downloaded early: %s", ref, dockerTail(pullErr, 4))
		pullErr = errors.New(dockerTail(pullErr, 1))
	}

	// Compose can move a tag before a timeout or nonzero exit. The deployer
	// serializes pulls and must be the sole writer of the local release tags.
	// Docker cannot conditionally restore a tag changed by a concurrent writer.
	cleanup := context.WithoutCancel(ctx)
	pulled, inspectErr := imageID(cleanup, ref)
	if inspectErr != nil && pullErr == nil {
		// Retry only to decide whether cleanup is safe. Do not retain this download.
		pullErr = inspectErr
		pulled, inspectErr = imageID(cleanup, ref)
	}
	if inspectErr != nil {
		return prefetchFailure(pullErr, "release tag could not be verified", inspectErr)
	}
	if pulled == "" {
		if pullErr == nil {
			pullErr = fmt.Errorf("image %s is missing after its pull", ref)
		}
		if previous != "" {
			if err := restorePrefetchTag(cleanup, ref, previous); err != nil {
				return prefetchFailure(pullErr, "release tag could not be restored", err)
			}
		}
		return pullErr
	}
	if pulled == previous {
		return pullErr
	}
	return finishPrefetch(ctx, prefetchRestore{Tag: tag, Reference: ref, Previous: &previous, Pulled: pulled}, pullErr)
}

func finishPrefetch(ctx context.Context, pending prefetchRestore, pullErr error) error {
	ref, previous := pending.Reference, *pending.Previous
	// Record only a change observed on both sides of the pull. Without a
	// durable marker, undo the move immediately and skip the cache update.
	saveErr := pending.save()
	if saveErr != nil {
		pullErr = prefetchFailure(pullErr, "early download could not be recorded", saveErr)
	} else if pullErr == nil {
		pullErr = keepPrefetch(ctx, ref, previous, pending.Pulled)
	}
	if err := restorePrefetchTag(context.WithoutCancel(ctx), ref, previous); err != nil {
		return prefetchFailure(pullErr, "release tag could not be restored", err)
	}
	if saveErr == nil {
		if err := clearPrefetchRestore(); err != nil {
			return prefetchFailure(pullErr, "early download record could not be cleared", err)
		}
	}
	return pullErr
}

func keepPrefetch(ctx context.Context, ref, previous, pulled string) error {
	name, _ := imageParts(ref)
	kept := name + ":prefetched"
	prior, err := imageID(ctx, kept)
	if err == nil && prior != "" && prior != previous && prior != pulled {
		docker(ctx, queryTimeout, nil, "rmi", kept)
	}
	if err == nil {
		_, err = docker(ctx, queryTimeout, nil, "tag", pulled, kept)
	}
	return err
}

// Reserve space for both failures in the 300-character deployment report.
func prefetchFailure(cause error, detail string, cleanupErr error) error {
	if cause == nil {
		return fmt.Errorf("%s: %w", detail, cleanupErr)
	}
	return fmt.Errorf("%s; %s: %s", clipText(dockerTail(cause, 1), 120), detail, clipText(dockerTail(cleanupErr, 1), 120))
}

func restorePrefetchTag(ctx context.Context, ref, previous string) error {
	if previous != "" {
		_, err := docker(ctx, queryTimeout, nil, "tag", previous, ref)
		return err
	}
	_, err := docker(ctx, queryTimeout, nil, "rmi", ref)
	if missingDockerObject(err) {
		return nil
	}
	return err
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
