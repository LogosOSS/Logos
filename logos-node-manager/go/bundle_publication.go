package main

import (
	"encoding/json"
	"errors"
	"log"
	"os"
	"path/filepath"
)

var errSavingSuccess = errors.New("cannot persist successful deployment")

func storageFailure(err error) bool {
	_, path := errors.AsType[*os.PathError](err)
	_, link := errors.AsType[*os.LinkError](err)
	return path || link
}

func successfulOutcome(outcome string) bool {
	return outcome == "succeeded" || outcome == "unchanged"
}

func (e engine) currentBundle() string {
	return filepath.Join(stateDirectory(), "compose", ".current", e.bundleName())
}

func (e engine) bundleMarker(directory string) string {
	return filepath.Join(directory, ".pending-"+e.bundleName())
}

type bundlePublication struct {
	ID          string `json:"id"`
	Tag         string `json:"tag"`
	RequestedAt string `json:"requested_at"`
}

func publicationFor(r Record) bundlePublication {
	return bundlePublication{r.stringValue("id"), r.stringValue("tag"), r.stringValue("requested_at")}
}

// The manager runs one deployment at a time. Keep its identity until the
// terminal record and its Compose file are durable. Older records need no marker.
func (e engine) stageBundlePublication(c change) error {
	if c.stringValue("compose_file") == "" {
		if _, err := os.Stat(e.currentBundle()); os.IsNotExist(err) {
			return nil
		}
	}
	data, err := json.Marshal(publicationFor(c.Record))
	if err != nil {
		return err
	}
	if err := atomicFile(e.bundleMarker(c.directory), data); err != nil {
		return err
	}
	return syncDirectory(c.directory)
}

// On restart, finish a committed publication before another deployment can
// take its rollback file from .current. An interrupted save can still leave
// the order in verification, in which case .current must stay untouched.
func (e engine) publishPendingBundle(directory string) error {
	marker := e.bundleMarker(directory)
	data, err := os.ReadFile(marker)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var pending bundlePublication
	if err := json.Unmarshal(data, &pending); err != nil {
		return err
	}
	if err := e.commitBundle(directory, pending); err != nil {
		return err
	}
	if err := os.Remove(marker); err != nil {
		return err
	}
	return syncDirectory(directory)
}

func (e engine) commitBundle(directory string, pending bundlePublication) error {
	r, err := loadRecord(directory, pending.ID)
	if err != nil {
		return err
	}
	// An older manager can prune a record and allow its ID to be reused.
	if r == nil || publicationFor(r) != pending || r["phase"] != "done" || !successfulOutcome(r.stringValue("outcome")) {
		return nil
	}
	// A previous attempt may have failed to sync the directory after rename.
	if err := syncDirectory(directory); err != nil {
		return err
	}
	if err := e.rememberBundle(r.stringValue("compose_file")); err != nil {
		return err
	}
	// A crash before deploy returns can also skip the automatic manager update.
	// Reusing the order ID makes the normal handoff and recovery idempotent.
	if err := enqueueSelfUpdate(change{directory, r}, e); err != nil {
		if storageFailure(err) {
			return err
		}
		// A conflicting order cannot be fixed by retrying the publication.
		log.Printf("Cannot queue automatic manager update: %v", err)
	}
	return nil
}

func (e engine) rememberBundle(source string) error {
	target := e.currentBundle()
	if source == "" {
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else {
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if err := atomicFile(target, data); err != nil {
			return err
		}
	}
	return syncDirectory(filepath.Dir(target))
}
