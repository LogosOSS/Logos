package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRecordIdentifiersAndTags(t *testing.T) {
	for _, value := range []string{"latest", "pr-1187", "v1.2.3", "1234567890-1", "A_b.c-d", "previous-1", "Previous", strings.Repeat("x", 64)} {
		if validateID(value) != nil || validateTag(value) != nil {
			t.Errorf("rejected ordinary ID or tag %q", value)
		}
	}
	for _, value := range []string{"", "../etc/passwd", "a/b", ".hidden", "-leading-dash", "a:b", "has space", "id\n", strings.Repeat("x", 129)} {
		if validateID(value) == nil || validateTag(value) == nil {
			t.Errorf("accepted invalid ID or tag %q", value)
		}
	}
	for _, value := range []string{"_tag", strings.Repeat("x", 65), strings.Repeat("x", 128)} {
		if validateID(value) == nil || validateTag(value) != nil {
			t.Errorf("expected tag only %q", value)
		}
	}
	dir := t.TempDir()
	for _, tag := range []string{"previous", "prefetched"} {
		if _, err := submitRecord(dir, newRecord(dir, tag, tag, "")); err == nil || !strings.Contains(err.Error(), "reserved") {
			t.Errorf("reserved tag %q returned %v", tag, err)
		}
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("reserved order published: %v, %v", entries, err)
	}
}

func TestRecordScanWarnsOncePerInvalidPath(t *testing.T) {
	var output bytes.Buffer
	old := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(old)
	names := []string{"run 1.json", "run-1 (copy).json", strings.Repeat("x", 65) + ".json", ".hidden.json", "line\n\"break.json"}
	for range 2 {
		dir := t.TempDir()
		if err := saveRecord(dir, newRecord(dir, "good", "v2", "")); err != nil {
			t.Fatal(err)
		}
		for _, name := range append(names, "ignored.txt") {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				rows, err := listRecords(dir)
				if err != nil || len(rows) != 1 || nextUnfinished(rows)["id"] != "good" {
					t.Errorf("unexpected scan %v, %v", rows, err)
				}
			})
		}
		wg.Wait()
		var latest bytes.Buffer
		if code := status(&command{json: true}, dir, "Deployment", &latest, io.Discard); code != 0 || !strings.Contains(latest.String(), `"id": "good"`) {
			t.Fatalf("latest record: %s", latest.String())
		}
		for _, name := range names {
			quoted := strconv.Quote(filepath.Join(dir, name))
			if n := strings.Count(output.String(), quoted); n != 1 {
				t.Errorf("expected one warning for %s, got %d", quoted, n)
			}
		}
	}
	if strings.Contains(output.String(), "line\n") || strings.Contains(output.String(), "ignored.txt") {
		t.Fatalf("invalid warning text %q", output.String())
	}
}

func TestRecordScanSkipsUnreadableAndDefaultsLegacyFields(t *testing.T) {
	dir := t.TempDir()
	for name, contents := range map[string]string{
		"broken.json": "{not json",
		"legacy.json": `{"id":"legacy","requested_at":"2026-01-01","future_field":1,"tag":"v2"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := listRecords(dir)
	if err != nil || len(rows) != 1 {
		t.Fatalf("readable records %v, %v", rows, err)
	}
	r := rows[0]
	if r["id"] != "legacy" || r["tag"] != "v2" || r["compose_file"] != "" || r["compose_sha256"] != "" || r["previous_compose_file"] != "" || r["compose_settled"] != false {
		t.Fatalf("legacy defaults %v", r)
	}
	if broken, err := loadRecord(dir, "broken"); err == nil || broken != nil {
		t.Fatalf("unreadable record %v, %v", broken, err)
	}
}

func readRecords(t *testing.T, dir string) []Record {
	t.Helper()
	rows, err := listRecords(dir)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRecordRestartResumesOldestUnfinished(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	dir := filepath.Join(root, "deployments")
	for _, order := range []struct{ id, at, phase string }{
		{"a-latest", "09", "queued"},
		{"c", "03", "queued"},
		{"b", "03", "pulling"},
		{"old", "01", "done"},
	} {
		r := newRecord(dir, order.id, "v2", "")
		r["requested_at"] = "2026-01-01T00:00:" + order.at
		r["phase"] = order.phase
		if err := saveRecord(dir, r); err != nil {
			t.Fatal(err)
		}
	}
	attached, err := submitRecord(dir, newRecord(dir, "b", "v2", ""))
	if err != nil || attached["phase"] != "pulling" {
		t.Fatalf("lost saved phase: %v, %v", attached, err)
	}
	var last Record
	for _, id := range []string{"b", "c", "a-latest"} {
		r := nextUnfinished(readRecords(t, dir))
		if r["id"] != id {
			t.Fatalf("expected %s, got %v", id, r)
		}
		r["phase"], r["outcome"], r["failure"] = "done", "rolled_back", "verify_failed"
		r["events"] = []any{map[string]any{"phase": "pulling", "at": r["requested_at"], "note": "retry"}}
		if err := saveRecord(dir, r); err != nil {
			t.Fatal(err)
		}
		last = r
	}
	if nextUnfinished(readRecords(t, dir)) != nil {
		t.Fatal("retried a finished deployment")
	}
	var out bytes.Buffer
	if code := dispatch([]string{"status", "--json"}, &out, &out); code != 0 {
		t.Fatal(out.String())
	}
	var latest Record
	if err := json.Unmarshal(out.Bytes(), &latest); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(latest, last) {
		t.Fatalf("status returned %v, want saved record %v", latest, last)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 4 {
		t.Fatalf("unexpected files %v, %v", entries, err)
	}
}

func TestRecordPruneKeepsNewestFinishedAndCurrentCompose(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	dir := filepath.Join(root, "deployments")
	bundle := func(name string) string { return filepath.Join(root, "compose", name, "worker.yml") }
	for i := range 5 {
		id := fmt.Sprintf("run-%d", i)
		r := newRecord(dir, id, "v2", "")
		r["requested_at"] = fmt.Sprintf("2026-01-01T00:00:0%d", i)
		r["phase"], r["outcome"] = "done", "succeeded"
		if err := saveRecord(dir, r); err != nil {
			t.Fatal(err)
		}
		if err := atomicFile(bundle(id), []byte("services: {}")); err != nil {
			t.Fatal(err)
		}
	}
	pending := newRecord(dir, "pending", "v2", "")
	pending["requested_at"] = "2025-12-31T23:59:59"
	if err := saveRecord(dir, pending); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(dir, "run 1.json")
	for _, path := range []string{ignored, bundle(".current")} {
		if err := atomicFile(path, []byte("keep")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		keep int
		want []string
	}{{2, []string{"pending", "run-3", "run-4"}}, {0, []string{"pending"}}} {
		pruneRecords(dir, readRecords(t, dir), tc.keep, nil)
		var ids []string
		for _, r := range readRecords(t, dir) {
			ids = append(ids, r.stringValue("id"))
		}
		if !slices.Equal(ids, tc.want) {
			t.Fatalf("keep=%d: unexpected orders %v", tc.keep, ids)
		}
		if !fileExists(ignored) || !fileExists(bundle(".current")) {
			t.Fatal("removed unrelated state")
		}
		if _, err := os.Stat(filepath.Join(dir, "run-0.json")); !os.IsNotExist(err) {
			t.Fatalf("pruned record still present: %v", err)
		}
		_, err := os.Stat(filepath.Dir(bundle("run-0")))
		if !os.IsNotExist(err) || fileExists(bundle("run-4")) != (tc.keep > 0) {
			t.Fatalf("keep=%d: unexpected compose bundles", tc.keep)
		}
	}
}

func TestRecordHeartbeatFreshness(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	path := filepath.Join(root, "heartbeat")
	if heartbeatFresh(root, 30) {
		t.Fatal("missing heartbeat considered fresh")
	}
	if err := atomicFile(path, []byte(utcNow())); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		age   time.Duration
		limit string
		code  int
	}{
		{0, "5", 0}, {120 * time.Second, "100", 1}, {120 * time.Second, "180", 0}, {-time.Minute, "0", 0},
	} {
		at := time.Now().Add(-tc.age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		if code := dispatch([]string{"ping", "--max-age", tc.limit}, io.Discard, io.Discard); code != tc.code {
			t.Errorf("age %v, limit %s: ping returned %d", tc.age, tc.limit, code)
		}
	}
}
