package main

import (
	"encoding/json"
	"strings"
	"testing"

	"logos.local/agent/prompts"
)

func TestAssessmentQueueUsesCurrentRevision(t *testing.T) {
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "")
	for _, tc := range []struct {
		name                 string
		revision             int
		kind, status, prompt string
		fix                  bool
	}{
		{"current revision", 1, "security-fix", "remediating", prompts.SecurityFix, true},
		{"new revision", 2, "security-analysis", "analyzing", prompts.SecurityAnalysis, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := securityDatabase(t)
			_, err := d.Exec(`INSERT INTO security_repositories(repo_slug,verification_command,created_by)
                VALUES ('example/fixture','make check','fixture');
                INSERT INTO security_incidents(advisory_id,title,severity,source_url,summary,importance,created_by)
                VALUES ('SAMPLE-1','Sample','high','https://example.invalid','Example','Example','fixture');`)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = d.Exec(sqlEnsureAssessments); err != nil {
				t.Fatal(err)
			}
			if _, err = d.Exec(`UPDATE security_assessments SET status='fix_available',revision=1,report='{"summary":"original"}'`); err != nil {
				t.Fatal(err)
			}
			due := func() secMap {
				t.Helper()
				rows, err := d.secRead(t.Context(), sqlDueAssessments, nil)
				if err != nil || len(rows) != 1 {
					t.Fatalf("due rows %d, error %v", len(rows), err)
				}
				return rows[0]
			}
			queue := func(row secMap) {
				t.Helper()
				if err := new(agentAPI).queueAssessment(t.Context(), d, row); err != nil {
					t.Fatal(err)
				}
			}
			row := due()
			if tc.revision != 1 {
				if _, err = d.Exec("UPDATE security_incidents SET revision=$1", tc.revision); err != nil {
					t.Fatal(err)
				}
				queue(row)
				row = due()
			}
			queue(row)
			queue(row)
			var task string
			var matched bool
			err = d.QueryRow(`SELECT s.task,
                (SELECT count(*) FROM agent_sessions)=1 AND (SELECT count(*) FROM security_assessment_events)=1
                AND s.status='queued' AND a.status=$1 AND s.trigger_kind=$2 AND a.revision=$3
                AND s.open_pull_request=$4 AND s.no_push<>$4 AND NOT s.deploy_to_dev
                AND s.verification_command='make check' AND w.ephemeral
                FROM agent_sessions s JOIN security_assessments a ON a.session_id=s.id
                JOIN agent_workspaces w ON w.id=s.workspace_id`, tc.status, tc.kind, tc.revision, tc.fix).Scan(&task, &matched)
			if err != nil || !matched {
				t.Fatalf("unexpected session for revision %d: %v", tc.revision, err)
			}
			prompt, raw, ok := strings.Cut(task, "\nEvidence snapshot:\n")
			if !ok || prompt == "" || prompt != tc.prompt {
				t.Fatal("incorrect task template")
			}
			var snapshot struct {
				Incident struct{ Revision int }
				Previous struct{ Summary string } `json:"previous_assessment"`
				Scans    []any                    `json:"image_scans"`
				Upstream []any
			}
			if err = json.Unmarshal([]byte(raw), &snapshot); err != nil || snapshot.Incident.Revision != tc.revision || snapshot.Previous.Summary != "original" || snapshot.Scans == nil || snapshot.Upstream == nil {
				t.Fatal("snapshot does not preserve the current revision and previous report", err)
			}
		})
	}
}
