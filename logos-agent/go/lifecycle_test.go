package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func testLifecycleSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`ALTER TABLE agent_sessions ADD COLUMN push_repo_slug text,ADD COLUMN checks_sha text,ADD COLUMN checks_watch text,
		ADD COLUMN container_id text;
		INSERT INTO agent_sessions(id,status,model,worker_id) VALUES(9,'starting','worker-model','worker')`); err != nil {
		t.Fatal(err)
	}
	n := 0
	run := func(worker, op, args string) (json.RawMessage, int64, error) {
		t.Helper()
		n++
		input := fmt.Sprintf(`{"_request_id":"10000000-0000-4000-8000-%012x","_issued_at":%d,%s}`, n, time.Now().Unix(), args)
		call, err := decodeWrite(strings.NewReader(input), op)
		if err != nil {
			t.Fatal(err)
		}
		res, ring, err := d.write(ctx, worker, call)
		if err == nil {
			again, notify, e := d.write(ctx, worker, call)
			if e != nil || string(again) != string(res) || notify != 0 {
				t.Fatal("replay", again, notify, e)
			}
		}
		return res, ring, err
	}
	for _, tc := range []struct {
		worker, op, args, result string
		ring                     int64
		err                      error
	}{
		{"other", "transition_session", `"session_id":9,"target":"running"`, "", 0, errNotAssigned},
		{"worker", "update_session", `"session_id":9,"inference_provider_id":12`, "", 0, errPatchFields},
		{"worker", "update_session", `"session_id":9,"checks_sha":"sha","checks_watch":"pending"`, "null", 0, nil},
		{"worker", "transition_session", `"session_id":9,"target":"queued","expected_status":"running"`, "false", 0, nil},
		{"worker", "transition_session", `"session_id":9,"target":"succeeded"`, "false", 0, nil},
		{"worker", "transition_session", `"session_id":9,"target":"running","worker_id":"another"`, "", 0, errTransitionFields},
		{"worker", "transition_session", `"session_id":9,"target":"running","started_at":"invalid"`, "", 0, errArguments},
		{"worker", "transition_session", `"session_id":9,"target":"running","expected_status":"starting","started_at":"2026-01-02T19:00:00Z"`, "true", 0, nil},
		{"worker", "transition_session", `"session_id":9,"target":"paused","capacity_reason":"yield"`, "true", 9, nil},
		{"worker", "transition_session", `"session_id":9,"target":"running"`, "true", 9, nil},
		{"worker", "transition_session", `"session_id":9,"target":"paused"`, "true", 9, nil},
		{"worker", "transition_session", `"session_id":9,"target":"failed","error":"fixture"`, "true", 9, nil},
		{"worker", "record_memory_peaks", `"samples":{"9":1200,"3":99999}`, "null", 0, nil},
		{"worker", "record_memory_peaks", `"samples":{"9":10}`, "null", 0, nil},
	} {
		res, ring, err := run(tc.worker, tc.op, tc.args)
		if !errors.Is(err, tc.err) || string(res) != tc.result || ring != tc.ring {
			t.Fatalf("%s %s: %s %d %v", tc.op, tc.args, res, ring, err)
		}
	}
	var status, model, sha string
	var watch string
	var peak int
	if err := d.QueryRow("SELECT status,model,checks_sha,checks_watch,memory_peak_bytes FROM agent_sessions WHERE id=9").Scan(&status, &model, &sha, &watch, &peak); err != nil || status != "failed" || model != "worker-model" || sha != "sha" || watch != "pending" || peak != 1200 {
		t.Fatal(status, model, sha, watch, peak, err)
	}
	if err := d.QueryRow("SELECT coalesce(memory_peak_bytes,0) FROM agent_sessions WHERE id=3").Scan(&peak); err != nil || peak != 0 {
		t.Fatal(peak, err)
	}
}
