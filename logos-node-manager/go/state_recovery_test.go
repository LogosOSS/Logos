package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRecordRestartSkipsDamagedUTF8(t *testing.T) {
	dir := t.TempDir()
	// The final byte of a multibyte character is missing, but the JSON delimiters remain.
	damaged := `{"id":"damaged","tag":"v2","requested_at":"2026-01-01","requested_by":"` + "\xe2\x82" + `"}`
	if err := os.WriteFile(filepath.Join(dir, "damaged.json"), []byte(damaged), 0600); err != nil {
		t.Fatal(err)
	}
	valid := newRecord(dir, "valid", "v2", "owner \ufffd")
	valid["requested_at"] = "2026-01-02"
	if err := saveRecord(dir, valid); err != nil {
		t.Fatal(err)
	}
	if got, err := loadRecord(dir, "damaged"); err == nil || got != nil {
		t.Error("loaded a record with invalid UTF-8")
	}
	if next := nextUnfinished(readRecords(t, dir)); next["id"] != "valid" || next["requested_by"] != valid["requested_by"] {
		t.Fatalf("resumed %v instead of the intact order", next["id"])
	}
}

func TestRecordRestartKeepsLastPublishedPhase(t *testing.T) {
	dir := t.TempDir()
	order := newRecord(dir, "run", "v2", "owner")
	if _, err := submitRecord(dir, order); err != nil {
		t.Fatal(err)
	}
	order["phase"], order["target_image_id"] = "verifying", "selected"
	if err := saveRecord(dir, order); err != nil {
		t.Fatal(err)
	}

	order["phase"], order["outcome"] = "done", "succeeded"
	future, err := json.Marshal(order)
	if err != nil {
		t.Fatal(err)
	}
	order["unencodable"] = func() {}
	if err := saveRecord(dir, order); err == nil {
		t.Fatal("unexpected write success")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 || files[0].Name() != "run.json" {
		t.Fatalf("files after failed save: %v, %v", files, err)
	}

	// A stopped writer can leave either a partial or a complete unpublished file.
	for name, data := range map[string][]byte{".run-early.tmp": future[:len(future)/2], ".run-late.tmp": future} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	rows := readRecords(t, dir)
	if pending := nextUnfinished(rows); len(rows) != 1 || pending["phase"] != "verifying" || pending["target_image_id"] != "selected" || pending["outcome"] != nil {
		t.Fatalf("unexpected recovery %v", rows)
	}

	delete(order, "unencodable")
	if err := saveRecord(dir, order); err != nil {
		t.Fatal(err)
	}
	rows = readRecords(t, dir)
	if len(rows) != 1 || nextUnfinished(rows) != nil || rows[0]["id"] != "run" || rows[0]["outcome"] != "succeeded" {
		t.Fatalf("finished order after restart: %v", rows)
	}
}

func TestRecordSubmissionDuringExclusiveCopy(t *testing.T) {
	const first = `{"id":"run","tag":"v2","requested_at":"2026-01-01",`
	const rest = `"requested_by":"owner","phase":"pulling"}`
	for _, tc := range []struct{ name, tag, remainder, problem string }{
		{"same tag", "v2", rest, ""},
		{"other tag", "v3", rest, "already used for tag v2"},
		{"interrupted writer", "v2", "", "exists but cannot be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "run.json")
				// A copy in progress has a complete source file and an incomplete destination.
				if err := os.WriteFile(filepath.Join(dir, ".run-copy.tmp"), []byte(first+rest), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(first), 0600); err != nil {
					t.Fatal(err)
				}
				if got := nextUnfinished(readRecords(t, dir)); got != nil {
					t.Fatal("scheduled a partial order")
				}
				expected := first + tc.remainder
				if tc.remainder != "" {
					time.AfterFunc(100*time.Millisecond, func() {
						if err := os.WriteFile(path, []byte(expected), 0600); err != nil {
							t.Error(err)
						}
					})
				}
				start := time.Now()
				got, err := submitRecord(dir, newRecord(dir, "run", tc.tag, "retry"))
				if elapsed := time.Since(start); elapsed != 200*time.Millisecond {
					t.Fatalf("retry took %s", elapsed)
				}
				if tc.problem == "" {
					if err != nil || got["requested_by"] != "owner" || got["phase"] != "pulling" || len(readRecords(t, dir)) != 1 {
						t.Fatalf("attach %v, %v", got, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), tc.problem) || got != nil {
					t.Fatalf("expected %q, got %v, %v", tc.problem, got, err)
				}
				if raw, err := os.ReadFile(path); err != nil || string(raw) != expected {
					t.Fatalf("changed first submission: %s (%v)", raw, err)
				}
			})
		})
	}
}

func TestRecordExclusiveCopyPreservesExistingOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "run.json")
	// A directory can be opened but fails on read, after the destination has been created.
	if err := copyExclusive(dir, path); err == nil {
		t.Fatal("copied a directory")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("partial order left behind: %v", err)
	}

	source := filepath.Join(dir, ".run-copy.tmp")
	const original = `{"id":"run","tag":"v2","requested_at":"2026-01-01"}`
	if err := os.WriteFile(source, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := copyExclusive(source, path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := copyExclusive(source, path); !os.IsExist(err) {
		t.Fatalf("second copy: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != original {
		t.Fatalf("changed original: %s, %v", raw, err)
	}
}
