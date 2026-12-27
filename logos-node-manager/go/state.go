package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// The daemon and one-shot commands exchange JSON files. Preserve fields written
// by other manager versions when attaching to an order or resuming after restart.
type Record map[string]any

func (r Record) stringValue(key string) string {
	s, _ := r[key].(string)
	return s
}

func utcNow() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00") }

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
var safeTag = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)

func validateID(id string) error {
	if !safeID.MatchString(id) {
		return fmt.Errorf("invalid deployment id %q: use 1 to 64 letters, digits, '.', '_' or '-'", id)
	}
	return nil
}

func validateTag(tag string) error {
	if !safeTag.MatchString(tag) {
		return fmt.Errorf("invalid image tag %q", tag)
	}
	switch tag {
	case "previous", "prefetched":
		return fmt.Errorf("the image tag %q is reserved", tag)
	}
	return nil
}

func stateDirectory() string {
	if dir := strings.TrimSpace(os.Getenv("NODE_MANAGER_STATE_DIR")); dir != "" {
		return dir
	}
	project := strings.TrimSpace(os.Getenv("NODE_MANAGER_PROJECT_DIR"))
	if project == "" {
		switch strings.ToLower(strings.TrimSpace(os.Getenv("NODE_MANAGER_KIND"))) {
		case "core":
			project = "/opt/logos"
		case "agent_worker":
			project = "/opt/logos-agent-worker"
		default:
			project = "/opt/logos-workernode"
		}
	}
	return filepath.Join(project, "node-manager")
}

func recordDefaults(directory string) Record {
	record := Record{
		"requested_by": "", "phase": "queued", "outcome": nil, "failure": nil, "message": "",
		"started_at": nil, "finished_at": nil, "attempts": 0,
		"previous_container_id": nil, "previous_image_id": nil, "previous_image_ref": nil,
		"target_image_ref": nil, "target_image_id": nil, "new_container_id": nil,
		"compose_file": "", "compose_sha256": "", "events": []any{},
	}
	if filepath.Base(directory) == "self-update" {
		record["handed_over_at"] = nil
		record["rollback_compose_file"] = ""
		record["cleaned_up"] = false
		record["previous_kept"] = false
		return record
	}
	for _, key := range []string{"previous_running", "stale_image_id", "drain_requested_at", "cordoned_at", "drained_at", "cordon_released_at", "session_before", "drained_requests", "reported_at"} {
		record[key] = nil
	}
	record["sole_replica_models"] = []any{}
	record["previous_container_ids"] = []any{}
	record["rollback_images_kept"] = false
	record["previous_tag"] = ""
	record["failure_logs"] = ""
	record["from_logos"] = false
	record["compose_settled"] = false
	record["agent_image_env"] = map[string]any{}
	record["previous_compose_file"] = ""
	return record
}

func newRecord(directory, id, tag, requestedBy string) Record {
	record := recordDefaults(directory)
	record["id"], record["tag"], record["requested_at"], record["requested_by"] = id, tag, utcNow(), requestedBy
	return record
}

func validState(directory string, r Record) bool {
	phases := []string{"queued", "swapping", "verifying", "rolling_back", "done"}
	failures := []string{"pull_failed", "swap_failed", "verify_failed", "rollback_failed", "internal_error"}
	if filepath.Base(directory) == "self-update" {
		phases = append(phases, "handed_over")
		failures = append(failures, "not_eligible", "helper_failed", "timed_out")
	} else {
		phases = append(phases, "pulling", "draining")
		failures = append(failures, "drain_timeout", "drain_blocked", "drain_unknown")
	}
	return slices.Contains(phases, r.stringValue("phase")) &&
		(r["outcome"] == nil || slices.Contains([]string{"succeeded", "unchanged", "failed", "rolled_back"}, r.stringValue("outcome"))) &&
		(r["failure"] == nil || slices.Contains(failures, r.stringValue("failure")))
}

func loadRecord(directory, id string) (Record, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(directory, id+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// The JSON decoder silently replaces invalid UTF-8. Never resume a damaged order.
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("invalid UTF-8 in record %s", id)
	}
	r := recordDefaults(directory)
	if err := json.Unmarshal(data, &r); err != nil {
		return nil, err
	}
	if r.stringValue("id") != id || validateTag(r.stringValue("tag")) != nil || r.stringValue("requested_at") == "" || !validState(directory, r) {
		return nil, fmt.Errorf("invalid record %s", id)
	}
	return r, nil
}

// The daemon and status reporters can scan the same store concurrently.
// Scope warnings by path so another store still reports the same filename.
var warnedRecordPaths sync.Map

func listRecords(directory string) ([]Record, error) {
	entries, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var records []Record
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || entry.IsDir() {
			continue
		}
		if !safeID.MatchString(id) {
			path := filepath.Join(directory, entry.Name())
			if _, warned := warnedRecordPaths.LoadOrStore(path, struct{}{}); !warned {
				log.Printf("Ignoring %q: its name is not a deployment id", path)
			}
			continue
		}
		record, err := loadRecord(directory, id)
		if err != nil {
			log.Printf("Ignoring unreadable record %s: %v", id, err)
		}
		if record != nil {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		left, right := records[i], records[j]
		if left["requested_at"] == right["requested_at"] {
			return left.stringValue("id") < right.stringValue("id")
		}
		return left.stringValue("requested_at") < right.stringValue("requested_at")
	})
	return records, nil
}

func nextUnfinished(records []Record) Record {
	for _, r := range records {
		if r.stringValue("phase") != "done" {
			return r
		}
	}
	return nil
}

func writeRecord(directory string, r Record, exclusive bool) error {
	id := r.stringValue("id")
	if err := validateID(id); err != nil {
		return err
	}
	if err := validateTag(r.stringValue("tag")); err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0755); err != nil {
		return err
	}
	// Honor the same host umask as the Python manager so operators retain read access.
	f, err := os.OpenFile(filepath.Join(directory, "."+id+"-"+rand.Text()+".tmp"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err = enc.Encode(r); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	path := filepath.Join(directory, id+".json")
	if exclusive {
		err = os.Link(f.Name(), path)
		// Local Docker volumes support hard links. For filesystems which do
		// not, publish exclusively; the retrying reader tolerates the write.
		if err != nil && !errors.Is(err, fs.ErrExist) {
			err = copyExclusive(f.Name(), path)
		}
	} else {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return err
	}
	return syncDirectory(directory)
}

func syncDirectory(directory string) error {
	dir, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func copyExclusive(source, destination string) error {
	sourceFile, err := os.Open(source)
	if err != nil {
		return err
	}
	defer sourceFile.Close()
	target, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0666)
	if err != nil {
		return err
	}
	if _, err = io.Copy(target, sourceFile); err == nil {
		err = target.Sync()
	}
	closeErr := target.Close()
	if err != nil || closeErr != nil {
		os.Remove(destination)
		return errors.Join(err, closeErr)
	}
	return nil
}

func saveRecord(directory string, r Record) error { return writeRecord(directory, r, false) }

func submitRecord(directory string, r Record) (Record, error) {
	// Attaching to a published order must also work on a full disk.
	if existing, err := loadRecord(directory, r.stringValue("id")); err == nil && existing != nil && existing["tag"] == r["tag"] {
		return existing, nil
	}
	if err := writeRecord(directory, r, true); !errors.Is(err, fs.ErrExist) {
		if err != nil {
			return nil, err
		}
		return r, nil
	}
	id := r.stringValue("id")
	existing, err := loadRecord(directory, id)
	if err != nil || existing == nil {
		time.Sleep(200 * time.Millisecond)
		existing, err = loadRecord(directory, id)
	}
	// A temporary read error must not turn a redelivery into a permanent refusal.
	if _, failed := errors.AsType[*fs.PathError](err); failed {
		return nil, err
	}
	if err != nil || existing == nil {
		return nil, fmt.Errorf("record %s exists but cannot be read", id)
	}
	if existing["tag"] != r["tag"] {
		return nil, fmt.Errorf("id %s is already used for tag %s", id, existing.stringValue("tag"))
	}
	return existing, nil
}
