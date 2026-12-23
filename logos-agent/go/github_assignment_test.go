package main

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func assignmentEvent(id int64, actor string) map[string]any {
	return map[string]any{
		"id": id, "event": "assigned", "assignee": map[string]string{"login": "aGeNt"},
		"actor": map[string]string{"login": actor},
	}
}

func TestAssignmentAuthority(t *testing.T) {
	for _, tc := range []struct {
		name                string
		actor, author       string
		pull, allow, report bool
	}{
		{"trusted issue", "writer", "owner", false, true, true},
		{"untrusted assignment", "outsider", "owner", false, false, false},
		{"missing assignment actor", "", "owner", false, false, false},
		{"unknown timeline", "unknown", "owner", false, false, false},
		{"failed lookup", "error", "owner", false, false, false},
		{"untrusted reporter", "writer", "outsider", false, true, false},
		{"no reporter", "writer", "", false, true, false},
		{"untrusted handover", "outsider", "owner", true, false, false},
		{"trusted handover", "writer", "owner", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
				switch r.URL.Path {
				case "/repos/example/project/issues":
					item := map[string]any{"number": 12, "title": "Report title", "body": "Report body", "user": map[string]string{"login": tc.author}}
					if tc.pull {
						item["pull_request"] = map[string]string{}
					}
					return []any{item}, 200, true
				case "/repos/example/project/issues/12/timeline":
					if tc.actor == "error" {
						return nil, 503, true
					}
					if tc.actor == "unknown" {
						return []any{}, 200, true
					}
					return []any{assignmentEvent(11, "owner"), assignmentEvent(22, tc.actor)}, 200, true
				case "/repos/example/project/pulls/12":
					if !tc.allow {
						t.Fatal("untrusted assignment reached pull request lookup")
					}
					return map[string]any{"number": 12, "head": map[string]any{"ref": "feature/change", "repo": map[string]string{"full_name": "example/project"}}}, 200, true
				}
				return nil, 0, false
			})
			p := newGitPoll(g, codingRepository{Slug: "example/project"})
			items, err := p.candidates(t.Context(), time.Time{}, "")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.allow {
				if len(items) != 0 {
					t.Fatal("untrusted assignment produced work")
				}
				return
			}
			if len(items) != 1 {
				t.Fatalf("got %d tasks", len(items))
			}
			task := items[0].task
			if strings.Contains(task, "Report title") != tc.report || strings.Contains(task, "Report body") != tc.report {
				t.Fatal("report visibility does not match reporter authorization")
			}
			if !tc.report && !strings.Contains(task, "title and body omitted") {
				t.Fatal("missing omission notice")
			}
		})
	}
}
func TestLatestAssignmentRequiresCompleteTimeline(t *testing.T) {
	for _, tc := range []struct {
		name    string
		pages   int
		actor   string
		eventID int64
	}{
		{"second page", 2, "writer", 99},
		{"newest assignment", 1, "outside", 22},
		{"page ceiling", 20, "", 0},
		{"revoked", 1, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
				if r.URL.Path != "/repos/example/project/issues/12/timeline" {
					t.Fatalf("unexpected lookup %s", r.URL.Path)
				}
				calls++
				if r.URL.Query().Get("page") != strconv.Itoa(calls) {
					t.Fatal("timeline pages out of order")
				}
				if calls < tc.pages || tc.name == "page ceiling" {
					items := make([]any, 100)
					for i := range items {
						items[i] = map[string]any{"event": "commented"}
					}
					items[0] = assignmentEvent(11, "owner")
					return items, 200, true
				}
				if tc.name == "revoked" {
					removed := assignmentEvent(12, "owner")
					removed["event"] = "unassigned"
					return []any{assignmentEvent(11, "writer"), removed}, 200, true
				}
				other := assignmentEvent(123, "writer")
				other["assignee"] = map[string]string{"login": "another-agent"}
				return []any{assignmentEvent(11, "owner"), assignmentEvent(tc.eventID, tc.actor), other}, 200, true
			})
			p := newGitPoll(g, codingRepository{Slug: "example/project"})
			event, ok := p.latestAssignment(t.Context(), 12)
			if ok != (tc.eventID != 0) || event.Actor.Login != tc.actor || event.ID != tc.eventID || calls != tc.pages {
				t.Fatalf("actor=%q id=%d ok=%v pages=%d", event.Actor.Login, event.ID, ok, calls)
			}
		})
	}
}
