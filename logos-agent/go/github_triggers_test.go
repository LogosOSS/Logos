package main

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func triggerFixture(t *testing.T, mutate func(*http.Request) (any, int, bool)) *gitHubClient {
	t.Helper()
	t.Setenv("LOGOS_AGENT_GITHUB_LOGIN", "Agent")
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "fixture")
	t.Setenv("LOGOS_AGENT_TRUSTED_TEAMS", "maintainers")
	t.Setenv("LOGOS_AGENT_REVIEW_TEAMS", "maintainers")
	t.Setenv("LOGOS_AGENT_REVIEW_BOTS", "review-app[bot]")
	return &gitHubClient{client: &http.Client{Transport: ghRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.URL.Host != "api.github.com" || r.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("unexpected API origin or credential")
		}
		var payload any
		code := 200
		ok := false
		if mutate != nil {
			payload, code, ok = mutate(r)
		}
		if !ok {
			code = 200
			switch {
			case strings.HasSuffix(r.URL.Path, "/memberships/writer"), strings.HasSuffix(r.URL.Path, "/memberships/owner"):
				payload = map[string]any{"state": "active"}
			case strings.Contains(r.URL.Path, "/memberships/"):
				code = 404
			case r.URL.Path == "/orgs/example/teams/maintainers":
				payload = map[string]any{"slug": "maintainers"}
			case strings.Contains(r.URL.Path, "/collaborators/"):
				payload = map[string]any{"permission": "write"}
			default:
				payload = []any{}
			}
		}
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(b)))}, nil
	})}}
}
func TestGitHubTriggerAuthorityAndBranches(t *testing.T) {
	unknown := false
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		if unknown && strings.HasPrefix(r.URL.Path, "/orgs/") {
			return nil, 403, true
		}
		return nil, 0, false
	})
	id := int64(2)
	p := newGitPoll(g, codingRepository{Slug: "example/project", ID: &id})
	if !p.writer(t.Context(), "writer") || p.writer(t.Context(), "outside") || p.writer(t.Context(), "") || p.readable(t.Context(), "other[bot]") || !p.readable(t.Context(), "review-app[bot]") {
		t.Fatal("team or bot authorization")
	}
	unknown = true
	if p.writer(t.Context(), "outside") {
		t.Fatal("cached team refusal changed mid-pass")
	}
	if !newGitPoll(g, p.repo).writer(t.Context(), "outside") {
		t.Fatal("no collaborator fallback when team membership is unavailable")
	}
	item := &gitItem{}
	for _, test := range []struct {
		owner, branch string
		permit        bool
	}{{"example/project", "feature/a", true}, {"example/project", "origin/main", false}, {"outside/fork", "feature/a", false}, {"Agent/fork", "logos/agent/fix", true}, {"Agent/fork", "someone/else", false}} {
		item.Head.Repo.FullName, item.Head.Ref = test.owner, test.branch
		if (p.branch(item) != "") != test.permit {
			t.Fatal(test)
		}
	}
	p.repo.ID = nil
	item.Head.Repo.FullName, item.Head.Ref = "Agent/fork", "logos/agent/fix"
	if p.branch(item) != "" {
		t.Fatal("primary repo implicitly allowed a fork")
	}
}
func TestTriggerCandidatesRespectAssignmentReviewConsentAndReadOnlyMentions(t *testing.T) {
	obj := func(n int, owner, title string) map[string]any {
		return map[string]any{"number": n, "title": title, "user": map[string]string{"login": owner}, "body": "described work"}
	}
	comment := func(id int, author, body, issue string) map[string]any {
		return map[string]any{"id": id, "user": map[string]string{"login": author}, "body": body, "issue_url": "https://api.github.com/repos/example/project/issues/" + issue}
	}
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		switch r.URL.Path {
		case "/repos/example/project/issues":
			a := obj(1, "outside", "Tidy docs")
			b := obj(2, "other", "Assigned PR")
			b["pull_request"] = map[string]string{}
			c := obj(9, "other", "Deferred")
			c["labels"] = []map[string]string{{"name": "blocked"}}
			return []any{a, b, c}, 200, true
		case "/repos/example/project/pulls":
			a := obj(3, "Agent", "Existing")
			b := obj(4, "other", "Reviewer requested")
			b["requested_teams"] = []map[string]string{{"slug": "maintainers"}}
			return []any{a, b}, 200, true
		case "/repos/example/project/pulls/2", "/repos/example/project/pulls/3", "/repos/example/project/pulls/5", "/repos/example/project/pulls/6":
			n, _ := strconv.Atoi(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
			item := obj(n, "someone", "Feature")
			item["head"] = map[string]any{"ref": "feature/change", "repo": map[string]string{"full_name": "example/project"}}
			return item, 200, true
		case "/repos/example/project/pulls/3/reviews":
			return []any{map[string]any{"id": 21, "state": "CHANGES_REQUESTED", "user": map[string]string{"login": "review-app[bot]"}, "body": "needs a test"}}, 200, true
		case "/repos/example/project/pulls/3/reviews/21/comments":
			return []any{comment(22, "review-app[bot]", "inline evidence", "3")}, 200, true
		case "/repos/example/project/issues/1/timeline", "/repos/example/project/issues/2/timeline":
			return []any{assignmentEvent(41, "writer")}, 200, true
		case "/repos/example/project/issues/4/timeline":
			return []any{map[string]any{"id": 99, "event": "review_requested", "actor": map[string]string{"login": "writer"}, "requested_team": map[string]string{"slug": "maintainers"}}}, 200, true
		case "/repos/example/project/issues/1/comments":
			return []any{comment(1, "writer", "trusted context", "1"), comment(2, "stranger", "untrusted-words", "1")}, 200, true
		case "/repos/example/project/issues/comments":
			return []any{comment(33, "stranger", "@Agent question", "5"), comment(35, "writer", "@Agent please check", "6"), comment(34, "stranger", "@Agent untrusted-words", "6"), comment(36, "someone", "@AgentBot other service", "6")}, 200, true
		}
		return nil, 0, false
	})
	p := newGitPoll(g, codingRepository{Slug: "example/project", Base: "main"})
	candidates, err := p.candidates(t.Context(), time.Now(), "House")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]triggerCandidate{}
	for _, c := range candidates {
		found[c.ref] = c
		if !strings.HasSuffix(c.task, "House") {
			t.Fatal(c.ref)
		}
	}
	if len(found) != 6 {
		t.Fatalf("%d: %v", len(found), found)
	}
	issue := found["issue-1"]
	if !strings.Contains(issue.task, "trusted context") || strings.Contains(issue.task, "untrusted-words") {
		t.Fatal(issue.task)
	}
	if c := found["pr-3-review-21"]; c.branch != "feature/change" || !strings.Contains(c.task, "[comment 22]") {
		t.Fatal(c)
	}
	if c := found["pr-2-assigned"]; c.branch == "" || c.kind != "takeover" {
		t.Fatal(c)
	}
	if c := found["pr-4-review-requested-team-maintainers-event-99"]; !strings.Contains(c.task, "exactly one word") || !strings.Contains(c.task, "Rejected") || !c.noPush || c.readRef != "refs/pull/4/head" || c.branch != "" {
		t.Fatal(c)
	}
	if c := found["thread-5-issue-33"]; !c.noPush || c.branch != "" || c.readRef != "refs/pull/5/head" {
		t.Fatal(c)
	}
	if c := found["thread-6-issue-35"]; c.noPush || c.branch == "" || strings.Contains(c.task, "untrusted-words") {
		t.Fatal(c)
	}
}

func TestIncompleteReviewTimelineNeverAuthorizesWork(t *testing.T) {
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		if strings.HasSuffix(r.URL.Path, "/timeline") {
			items := make([]any, 100)
			for i := range items {
				items[i] = map[string]any{"event": "review_requested", "id": i + 1, "actor": map[string]string{"login": "writer"}, "requested_reviewer": map[string]string{"login": "Agent"}}
			}
			return items, 200, true
		}
		return nil, 0, false
	})
	p := newGitPoll(g, codingRepository{Slug: "example/project"})
	u, _, _, err := p.requester(t.Context(), gitItem{Number: 1, RequestedReviewers: []gitUser{{Login: "Agent"}}})
	if err != nil || u != "" {
		t.Fatal(u, err)
	}
}

func testTriggerQueueSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.Exec(`ALTER TABLE team_repositories ADD COLUMN agent_comments_scanned_at timestamptz;
	 UPDATE team_repositories SET agent_enabled=true WHERE id=909`); err != nil {
		t.Fatal(err)
	}
	links, err := d.codingRepositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.IndexFunc(links, func(r codingRepository) bool { return r.ID != nil && *r.ID == 909 })
	if idx < 0 {
		t.Fatal(links)
	}
	repo := links[idx]
	selected, err := d.inferenceSelection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := triggerCandidate{ref: "repo:example/readonly:pr-7-review-requested-writer-event-1", kind: "review-request", noPush: true, readRef: "refs/pull/7/head", task: "review without publishing", workspace: "pr-7", reply: "issue:7", urgency: priorityOf("review", nil)}
	id, err := d.queueTrigger(ctx, repo, c, selected)
	if err != nil || id == 0 {
		t.Fatal(id, err)
	}
	var base, slug, ref string
	var readonly bool
	if err := d.QueryRow("SELECT w.base_branch,s.repo_slug,s.trigger_ref,s.no_push AND NOT s.open_pull_request FROM agent_sessions s JOIN agent_workspaces w ON w.id=s.workspace_id WHERE s.id=$1", id).Scan(&base, &slug, &ref, &readonly); err != nil || base != "refs/pull/7/head" || slug != repo.Slug || ref != c.ref || !readonly {
		t.Fatal(base, slug, ref, readonly, err)
	}
	if got, err := d.queueTrigger(ctx, repo, c, selected); err != nil || got != 0 {
		t.Fatal(got, err)
	}
	known, err := d.handled(ctx, []string{c.ref, "unknown"})
	if err != nil || len(known) != 1 || !known[c.ref] {
		t.Fatal(known, err)
	}
	var workspaceID int64
	if err := d.QueryRow("SELECT workspace_id FROM agent_sessions WHERE id=$1", id).Scan(&workspaceID); err != nil {
		t.Fatal(err)
	}
	reserve := func(label, want string) {
		t.Helper()
		tx, err := d.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		got, err := reserveTriggerWorkspace(ctx, tx, repo, base, label)
		if err != nil || got != workspaceID {
			t.Fatal(label, got, workspaceID, err)
		}
		var name string
		if err := tx.QueryRow("SELECT name FROM agent_workspaces WHERE id=$1", got).Scan(&name); err != nil || name != repo.prefix()+want {
			t.Fatal(name, want, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.Exec("UPDATE agent_sessions SET status='succeeded' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	reserve("renamed", "renamed")
	if _, err := d.Exec("INSERT INTO agent_workspaces(name,base_branch,created_by,volume_name) VALUES($1,'another','operator',$2)", repo.prefix()+"occupied", freshVolume()); err != nil {
		t.Fatal(err)
	}
	reserve("occupied", "renamed")
	if _, err := d.Exec("UPDATE agent_workspaces SET created_by='operator' WHERE id=$1", workspaceID); err != nil {
		t.Fatal(err)
	}
	reserve("untouched", "renamed")
	now := time.Now().UTC().Truncate(time.Microsecond)
	if !d.commentWindow(ctx, repo, now).Equal(now.Add(-24 * time.Hour)) {
		t.Fatal("wrong fresh lookback")
	}
	if err := d.recordWindow(ctx, repo, now.AddDate(0, 0, -12)); err != nil {
		t.Fatal(err)
	}
	if !d.commentWindow(ctx, repo, now).Equal(now.AddDate(0, 0, -7)) {
		t.Fatal("missing lookback bound")
	}
	if err := d.recordWindow(ctx, repo, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !d.commentWindow(ctx, repo, now).Equal(now.Add(-time.Hour)) {
		t.Fatal("did not preserve recent cursor")
	}
	if _, err := d.Exec("UPDATE team_repositories SET agent_enabled=false WHERE id=909"); err != nil {
		t.Fatal(err)
	}
	c.ref += "revoked"
	if got, err := d.queueTrigger(ctx, repo, c, selected); err != nil || got != 0 {
		t.Fatal(got, err)
	}
}

func issueComments(author string, count int) []map[string]any {
	comments := make([]map[string]any, 0, count)
	for i := range count {
		comments = append(comments, map[string]any{
			"user": map[string]string{"login": author},
			"body": "Comment [" + strconv.Itoa(i) + "]",
		})
	}
	return comments
}

func checkQueuedIssueTasks(t *testing.T, d database) {
	t.Helper()
	task := func(ref string) string {
		t.Helper()
		var text string
		if err := d.QueryRow(`SELECT task FROM agent_sessions
            WHERE trigger_ref=$1 AND trigger_kind='issue' AND status='queued'
              AND branch_name IS NULL AND open_pull_request AND NOT no_push`, ref).Scan(&text); err != nil {
			t.Fatalf("queued writable issue %s: %v", ref, err)
		}
		return text
	}
	trusted := task("issue-804235")
	for _, want := range []string{"issue #804235", "Assigned task", "Update the project input format.", "Keep the last instruction."} {
		if !strings.Contains(trusted, want) {
			t.Errorf("assigned task missing %q", want)
		}
	}
	if strings.Contains(trusted, "Comment [") {
		t.Error("untrusted comments in assigned task")
	}
	redacted := task("issue-804239")
	if strings.Contains(redacted, "Outside title") || strings.Contains(redacted, "Outside body") || !strings.Contains(redacted, "title and body omitted") {
		t.Error("untrusted report was not withheld with a notice")
	}
	if !strings.Contains(redacted, "5 older comment(s)") || !strings.Contains(redacted, "incomplete") {
		t.Error("omitted comments were not disclosed")
	}
	if strings.Contains(redacted, "Comment [4]") || !strings.Contains(redacted, "Comment [5]") || !strings.Contains(redacted, "Comment [44]") {
		t.Error("expected the 40 most recent trusted comments")
	}
}

func testFullRepositoryPoll(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("LOGOS_AGENT_REPO_SLUG", "example/project")
	t.Setenv("LOGOS_INTERNAL_SECRET", "test")
	t.Setenv("LOGOS_AGENT_TRIGGERS_ENABLED", "true")
	t.Setenv("LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC", "-1")
	if _, err := d.Exec("UPDATE team_repositories SET agent_enabled=false; UPDATE agent_controls SET mode='paused',max_parallel=0; DELETE FROM agent_inference_settings"); err != nil {
		t.Fatal(err)
	}
	calls := 0
	acknowledgments := make(map[string]int)
	blocked := false
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		switch r.URL.Path {
		case "/repos/example/project/issues":
			calls++
			return []map[string]any{
				{"number": 804235, "title": "Assigned task", "body": "Update the project input format.", "user": map[string]string{"login": "owner"}},
				{"number": 804239, "title": "Outside title", "body": "Outside body", "user": map[string]string{"login": "outsider"}},
				{"number": 804236, "title": "Unauthorized issue"},
				{"number": 804237, "title": "Assignment could not be verified"},
				{"number": 804238, "title": "Unauthorized pull request", "pull_request": map[string]string{}},
			}, 200, true
		case "/repos/example/project/issues/804236/timeline", "/repos/example/project/issues/804238/timeline":
			return []any{assignmentEvent(22, "outsider")}, 200, true
		case "/repos/example/project/issues/804237/timeline":
			return []any{}, 200, true
		case "/repos/example/project/pulls/804238":
			return map[string]any{"number": 804238, "head": map[string]any{"ref": "feature/change", "repo": map[string]string{"full_name": "example/project"}}}, 200, true
		case "/repos/example/project/issues/804235/comments":
			return append(issueComments("outsider", 60), map[string]any{"user": map[string]string{"login": "writer"}, "body": "Keep the last instruction."}), 200, true
		case "/repos/example/project/issues/804239/comments":
			return issueComments("writer", 45), 200, true
		case "/repos/example/project/issues/804235/timeline", "/repos/example/project/issues/804239/timeline":
			return []any{assignmentEvent(41, "writer")}, 200, true
		case "/repos/example/project/issues/804235/reactions", "/repos/example/project/issues/804239/reactions":
			ref := "issue-" + strings.Split(r.URL.Path, "/")[5]
			acknowledgments[ref]++
			var reaction struct{ Content string }
			if err := json.NewDecoder(r.Body).Decode(&reaction); err != nil || reaction.Content != "eyes" {
				t.Fatal("missing eyes reaction", err)
			}
			if r.Method != "POST" {
				t.Fatal(r.Method)
			}
			var queued bool
			if err := d.QueryRow("SELECT EXISTS(SELECT 1 FROM agent_sessions WHERE trigger_ref=$1 AND open_pull_request AND status='queued')", ref).Scan(&queued); err != nil || !queued {
				t.Fatal("acknowledged before commit", ref, err)
			}
			return map[string]any{"content": "eyes"}, 201, true
		case "/repos/example/project/issues/comments":
			if blocked {
				return nil, 429, true
			}
		}
		return nil, 0, false
	})
	api := newAPI(d, "/unused")
	defer api.close()
	api.github = *g
	for i, want := range []int{2, 0} {
		n, err := api.pollRepositories(ctx, d, time.Now().UTC())
		if err != nil || n != want {
			t.Fatalf("pass %d queued %d, error %v", i, n, err)
		}
	}
	checkQueuedIssueTasks(t, d)
	if calls != 2 || acknowledgments["issue-804235"] != 1 || acknowledgments["issue-804239"] != 1 {
		t.Fatal(calls, acknowledgments)
	}
	var denied int
	if err := d.QueryRow("SELECT count(*) FROM agent_sessions WHERE trigger_ref IN ('issue-804236','issue-804237','pr-804238-assigned')").Scan(&denied); err != nil || denied != 0 {
		t.Fatal("untrusted assignment reached the queue", denied, err)
	}
	var old time.Time
	if err := d.QueryRow("SELECT comments_scanned_at FROM agent_controls WHERE id=1").Scan(&old); err != nil {
		t.Fatal(err)
	}
	blocked = true
	n, err := api.pollRepositories(ctx, d, time.Now().UTC())
	if err == nil || n != 0 {
		t.Fatal(n, err)
	}
	var after time.Time
	if err := d.QueryRow("SELECT comments_scanned_at FROM agent_controls WHERE id=1").Scan(&after); err != nil || !after.Equal(old) {
		t.Fatal(after, old, err)
	}
}

func TestInlineThreadsGroupRepliesAndFilterUntrustedContext(t *testing.T) {
	comment := func(id, parent int, user, body string) map[string]any {
		return map[string]any{"id": id, "in_reply_to_id": parent, "user": map[string]string{"login": user}, "body": body, "pull_request_url": "/pulls/7"}
	}
	root := comment(10, 0, "writer", "original feedback")
	reply := comment(11, 10, "owner", "please revise")
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		switch r.URL.Path {
		case "/repos/example/project/pulls/comments":
			return []any{root, reply, comment(12, 10, "Agent", "own message"), comment(13, 10, "unknown[bot]", "bot noise"), comment(14, 10, "writer", "already read")}, 200, true
		case "/repos/example/project/pulls/7/comments":
			return []any{root, reply, comment(20, 0, "writer", "other context"), comment(21, 0, "outside", "untrusted-words")}, 200, true
		}
		return nil, 0, false
	})
	p := newGitPoll(g, codingRepository{Slug: "example/project", Base: "main"})
	for _, unknown := range []bool{false, true} {
		prs := map[int64]assignedPull{7: {item: gitItem{Title: "Sample"}, branch: "feature/change", unknown: unknown}}
		got, err := p.threads(t.Context(), time.Now(), prs, map[int64]bool{14: true}, "House")
		if err != nil || len(got) != 1 || got[0].ref != "thread-7-inline-10-11" || got[0].deferred != unknown {
			t.Fatal(got, err)
		}
		if unknown {
			continue
		}
		c := got[0]
		if c.reply != "review_comment:7:10" || c.noPush || !strings.Contains(c.task, "please revise") || !strings.Contains(c.task, "other context") || strings.Contains(c.task, "untrusted-words") {
			t.Fatal(c)
		}
	}
}

func TestTriggerPrioritiesAcceptStringAndObjectLabels(t *testing.T) {
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		if r.URL.Path == "/repos/example/project/issues/1/timeline" || r.URL.Path == "/repos/example/project/issues/3/timeline" {
			return []any{assignmentEvent(43, "writer")}, 200, true
		}
		if r.URL.Path != "/repos/example/project/issues" {
			return nil, 0, false
		}
		return []map[string]any{
			{"number": 1, "labels": []any{"  BUG ", map[string]string{"name": "documentation"}}},
			{"number": 2, "labels": []any{map[string]string{"name": "critical"}, " BLOCKED "}},
			{"number": 3, "labels": []any{"enhancement", map[string]string{"name": "security"}}},
		}, 200, true
	})
	p := newGitPoll(g, codingRepository{Slug: "example/project"})
	items, err := p.candidates(t.Context(), time.Time{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ref != "issue-1" || items[0].urgency.value != 70 || items[1].ref != "issue-3" || items[1].urgency.value != 90 {
		t.Fatalf("unexpected issue priorities or refusal: %+v", items)
	}
}
