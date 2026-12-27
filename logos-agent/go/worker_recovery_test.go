package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func testRecoverySQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	read := func(op, input string) (json.RawMessage, error) {
		t.Helper()
		var args map[string]any
		dec := json.NewDecoder(strings.NewReader(input))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			t.Fatal(err)
		}
		return d.recoveryRead(ctx, "worker", op, args)
	}
	for _, tc := range []struct {
		op, args, field string
		want            error
	}{
		{"get_session", `{"session_id":1}`, `"worker_id":"worker"`, nil},
		{"get_session", `{"session_id":1,"include_pauses":true}`, `"paused_seconds": 60`, nil},
		{"get_session", `{"session_id":3}`, "", errNotAssigned},
		{"sessions_in_status", `{"status":"starting"}`, `"status":"starting"`, nil},
		{"sessions_in_status", `{"status":"other"}`, "", errArguments},
		{"sessions_awaiting_checks", `{}`, `"checks_sha":"sha"`, nil},
		{"sandbox_permissions", `{"link_id":1,"repo_slug":"Owner/Project"}`, `"agent_egress_unrestricted": true`, nil},
		{"sandbox_permissions", `{"link_id":1,"repo_slug":"Changed/Project"}`, `"agent_egress_unrestricted": false`, nil},
		{"sandbox_permissions", `{"link_id":null,"repo_slug":null}`, `"agent_egress_unrestricted":false`, nil},
		{"published_checkout_fork", `{"workspace_id":12,"repo_slug":"Owner/Project","branch":"none"}`, "null", nil},
		{"published_checkout_fork", `{"workspace_id":21,"repo_slug":"Owner/Project","branch":"none"}`, "", errWorkspaceOwner},
		{"disposable_workspaces", `{"idle_before":"2026-01-01"}`, "[]", nil},
	} {
		value, err := read(tc.op, tc.args)
		if !errors.Is(err, tc.want) || !strings.Contains(string(value), tc.field) {
			t.Errorf("%s %s: %v %s", tc.op, tc.args, err, value)
		}
	}
	n := 0
	write := func(op, args string) (json.RawMessage, error) {
		n++
		call, e := decodeWrite(strings.NewReader(fmt.Sprintf(`{"_request_id":"a0000000-0000-4000-8000-%012x","_issued_at":%d,%s}`, n, time.Now().Unix(), args)), op)
		if e != nil {
			t.Fatal(e)
		}
		res, _, err := d.write(ctx, "worker", call)
		return res, err
	}
	if _, err := write("set_workspace_base_branch", `"workspace_id":21,"base_branch":"feature"`); !errors.Is(err, errWorkspaceOwner) {
		t.Fatal(err)
	}
	if _, err := write("set_workspace_base_branch", `"workspace_id":30,"base_branch":"feature"`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ sql, want string }{
		{"SELECT 1", "false"},
		{"UPDATE agent_workspaces SET ephemeral=true,volume_name='logos_agent_ws_ephemeral' WHERE id=30", "false"},
		{"UPDATE agent_sessions SET status='failed',finished_at=now() WHERE id=30", "true"},
	} {
		if _, err := d.Exec(tc.sql); err != nil {
			t.Fatal(err)
		}
		raw, err := write("archive_workspace", `"workspace_id":30`)
		if err != nil || string(raw) != tc.want {
			t.Fatal(string(raw), err)
		}
	}
	var volume, branch string
	var archived bool
	if err := d.QueryRow("SELECT volume_name,base_branch,archived_at IS NOT NULL FROM agent_workspaces WHERE id=30").Scan(&volume, &branch, &archived); err != nil || !archived || volume == "logos_agent_ws_ephemeral" || branch != "feature" {
		t.Fatal(volume, branch, archived, err)
	}
}
