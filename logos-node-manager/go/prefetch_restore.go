package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
)

// This is a verified tag change, never an order to deploy the image. An
// explicitly empty previous ID means the tag did not exist before the pull.
type prefetchRestore struct {
	Tag       string  `json:"tag"`
	Reference string  `json:"reference"`
	Previous  *string `json:"previous"`
	Pulled    string  `json:"pulled"`
}

func prefetchMarker() string {
	return filepath.Join(stateDirectory(), ".prefetch-restore")
}

func (p prefetchRestore) save() error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err = atomicFile(prefetchMarker(), data); err != nil {
		return err
	}
	return syncDirectory(stateDirectory())
}

func clearPrefetchRestore() error {
	if err := os.Remove(prefetchMarker()); err != nil {
		return err
	}
	return syncDirectory(stateDirectory())
}

// Retain the evidence for manual inspection. An unusable record must
// never authorize a tag change or block future explicit orders forever.
func deferPrefetchRestore(reason string) error {
	path := prefetchMarker()
	if err := os.Rename(path, path+".manual-"+rand.Text()); err != nil {
		return err
	}
	log.Printf("Check the worker release tag before a manual restart: %s", reason)
	return syncDirectory(stateDirectory())
}

func fullImageID(id string) bool {
	value, ok := strings.CutPrefix(id, "sha256:")
	return ok && hexDigest.MatchString(value)
}

func pendingPrefetchRestore(e engine) (*prefetchRestore, error) {
	if e.kind != "worker" {
		return nil, nil
	}
	data, err := os.ReadFile(prefetchMarker())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p prefetchRestore
	if json.Unmarshal(data, &p) != nil || validateTag(p.Tag) != nil || p.Reference == "" || p.Previous == nil || !fullImageID(p.Pulled) ||
		(*p.Previous != "" && !fullImageID(*p.Previous)) || *p.Previous == p.Pulled {
		return nil, deferPrefetchRestore("invalid early download restoration record")
	}
	return &p, nil
}

// Recheck the Compose mapping, current tag and actual container before
// replaying a tag change. An operator may have intervened during downtime.
func (p prefetchRestore) resume(ctx context.Context, e engine) error {
	e.usePrefetchBundle()
	ref, err := e.imageReference(ctx, p.Tag)
	if err != nil {
		// A crash can leave only the marker to remove. A missing host
		// Compose file need not block an order with its own bundle if the
		// recorded tag already points to exactly its original image.
		if ctx.Err() == nil && !strings.HasPrefix(p.Reference, "-") {
			if current, checkErr := imageID(ctx, p.Reference); checkErr == nil && current == *p.Previous {
				return clearPrefetchRestore()
			}
		}
		return err
	}
	if ref != p.Reference {
		log.Print("The worker image reference changed. Leaving the earlier download untouched.")
		return clearPrefetchRestore()
	}
	current, err := imageID(ctx, ref)
	if err != nil {
		return err
	}
	if current != p.Pulled {
		if current != *p.Previous {
			log.Print("The worker tag changed. Leaving it untouched.")
		}
		return clearPrefetchRestore()
	}
	item, err := inspectOne(ctx, e.container)
	if err != nil {
		return err
	}
	if item != nil && item.Image == p.Pulled && item.Config.Image == ref {
		log.Print("The worker already uses the downloaded image. Leaving its tag untouched.")
		return clearPrefetchRestore()
	}
	if err = restorePrefetchTag(ctx, ref, *p.Previous); err != nil {
		if *p.Previous != "" && missingDockerObject(err) {
			id, inspectErr := imageID(ctx, *p.Previous)
			if inspectErr == nil && id == "" {
				return deferPrefetchRestore("the previous image is missing")
			}
		}
		return err
	}
	return clearPrefetchRestore()
}
