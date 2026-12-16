package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestStateSurvivesRolloutAndConcurrentSubmissions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NODE_MANAGER_STATE_DIR", root)
	dir := filepath.Join(root, "deployments")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if _, err := submitRecord(dir, newRecord(dir, "first", "v2", fmt.Sprint(i))); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("published records %v (%v)", entries, err)
	}
	original, err := loadRecord(dir, "first")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := submitRecord(dir, newRecord(dir, "first", "v2", "other")); err != nil || r["requested_by"] != original["requested_by"] {
		t.Fatalf("attach %v %v", r, err)
	}
	if _, err := submitRecord(dir, newRecord(dir, "first", "v3", "other")); err == nil {
		t.Fatal("reused id with another tag")
	}

	// Older deployed versions omit fields introduced for the agent worker.
	const old = `{"id":"older","requested_at":"2020-01-01","tag":"v1","phase":"done","outcome":"rolled_back","failure":"verify_failed","failure_logs":"log tail","extra_from_another_version":true}`
	if err := os.WriteFile(filepath.Join(dir, "older.json"), []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := loadRecord(dir, "older")
	if err != nil || r["compose_file"] != "" || r["extra_from_another_version"] != true {
		t.Fatalf("legacy record %v (%v)", r, err)
	}
	for _, tc := range []struct {
		args     []string
		code     int
		contains string
	}{
		{[]string{"wait", "older", "--timeout", "0"}, 10, "log tail"},
		{[]string{"status", "--json", "older"}, 0, `"extra_from_another_version": true`},
		{[]string{"status", "older", "--logs"}, 0, "log tail"},
		{[]string{"deploy", "--tag", "previous", "--id", "x"}, 2, "reserved"},
		{[]string{"deploy", "--tag", "v1", "--id", "x", "--wait", "--until-pulled"}, 2, "mutually exclusive"},
		{[]string{"status", "no-such-id"}, 3, "there is no such deployment"},
		{[]string{"self-update", "--id", "upgrade", "--tag", "v2"}, 0, "Self-update upgrade is queued"},
		{[]string{"self-update-status", "--json"}, 0, `"previous_kept": false`},
	} {
		var out, stderr bytes.Buffer
		if got := dispatch(tc.args, &out, &stderr); got != tc.code || !bytes.Contains(append(out.Bytes(), stderr.Bytes()...), []byte(tc.contains)) {
			t.Errorf("%v returned %d, stdout %q, stderr %q", tc.args, got, out.String(), stderr.String())
		}
	}
	var out bytes.Buffer
	if dispatch([]string{"status", "first", "--json"}, &out, &out) != 0 {
		t.Fatal(out.String())
	}
	var decoded Record
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil || decoded["id"] != "first" || decoded["previous_running"] != nil {
		t.Fatalf("JSON status %s", out.Bytes())
	}
}

func TestStateFileCannotSelectAnotherOrder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "deployments")
	r := newRecord(dir, "on-disk", "tag", "")
	if err := saveRecord(dir, r); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "on-disk.json"), filepath.Join(dir, "different.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRecord(dir, "different"); err == nil {
		t.Fatal("accepted mismatched record identity")
	}
}
