package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func (f fixtureStore) activeTriggers(context.Context) (int, error) { return 4, f.check }

func TestPollLifecycleAndAuthenticatedStatus(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	t.Setenv("LOGOS_AGENT_TRIGGERS_ENABLED", "true")
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		api.triggers.loop(ctx, time.Hour, func(ctx context.Context) (int, error) { close(started); <-ctx.Done(); return 0, ctx.Err() })
	}()
	<-started
	req := func(method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(method, "/triggers", nil))
		return w
	}
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "false")
	if w := req("GET"); w.Code != 401 {
		t.Fatal(w.Code)
	}
	if w := req("POST"); w.Code != 405 {
		t.Fatal(w.Code)
	}
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	var view map[string]any
	if w := req("GET"); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || view["polling"] != true || view["active_sessions"] != 4.0 {
		t.Fatal(w.Code, w.Body)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("poller did not drain")
	}
	if w := req("GET"); !strings.Contains(w.Body.String(), `"polling":false`) {
		t.Fatal(w.Body)
	}
}

func TestNightlyDiscoveryPinsOnlyProvenReleasesAndDueBranches(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	date := now.AddDate(0, 0, -31)
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	tag := strings.Repeat("c", 40)
	pointer := strings.Repeat("d", 40)
	link := analysisLink{ID: 7, Slug: "team/Linked", Branch: "v/1", SuccessID: 42, Commit: base, Finished: &date}
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "test-token")
	t.Setenv("LOGOS_AGENT_ANALYSIS_REFRESH_DAYS", "30")
	ancestor := "behind"
	queries := 0
	api := setup(t, fixtureStore{}, "/unused")
	api.github.client = &http.Client{Transport: ghRoundTrip(func(r *http.Request) (*http.Response, error) {
		queries++
		if r.URL.Host != "api.github.com" || r.URL.Scheme != "https" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatal(r.URL.Host)
		}
		var out string
		switch r.URL.EscapedPath() {
		case "/repos/team/Linked/git/ref/heads/v%2F1":
			out = fmt.Sprintf(`{"ref":"refs/heads/v/1","object":{"type":"commit","sha":"%s"}}`, head)
		case "/repos/team/Linked/releases":
			out = `[{"id":2,"tag_name":"older","draft":true,"prerelease":false,"published_at":"2025-12-31T12:00:00Z"},{"id":1,"tag_name":"v1","draft":false,"prerelease":false,"published_at":"2025-12-27T00:00:00Z"}]`
		case "/repos/team/Linked/git/ref/tags/v1":
			out = fmt.Sprintf(`{"object":{"type":"tag","sha":"%s"}}`, pointer)
		case "/repos/team/Linked/git/tags/" + pointer:
			out = fmt.Sprintf(`{"object":{"type":"commit","sha":"%s"}}`, tag)
		case "/repos/team/Linked/compare/" + tag + "..." + head:
			out = `{"status":"ahead"}`
		case "/repos/team/Linked/compare/" + tag + "..." + base:
			out = fmt.Sprintf(`{"status":%q}`, ancestor)
		default:
			t.Fatal(r.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(out))}, nil
	})}
	discovery := newReleaseDiscovery(&api.github)
	target, err := discovery.target(t.Context(), now, link)
	if err != nil || target == nil || target.SHA != tag || target.Kind != "release" || target.Cycle != "42" {
		t.Fatal(target, err)
	}
	before := queries
	if _, err := discovery.target(t.Context(), now, link); err != nil || queries != before {
		t.Fatal(queries, err)
	}
	link.Covered = []string{tag}
	target, err = discovery.target(t.Context(), now, link)
	if err != nil || target == nil || target.Kind != "branch" || target.SHA != head {
		t.Fatal(target, err)
	}
	ref := fmt.Sprintf("workflow-analysis:7:%s:%s:branch:42", target.Scope, head)
	link.Attempts = []string{ref, ref, ref}
	if target, err = discovery.target(t.Context(), now, link); err != nil || target != nil {
		t.Fatal(target, err)
	}
	link.Attempts = nil
	link.Covered = nil
	ancestor = "unknown"
	date = now.Add(-time.Hour)
	if target, err = newReleaseDiscovery(&api.github).target(t.Context(), now, link); err != nil || target != nil {
		t.Fatal(target, err)
	}
	if sha := discovery.head(t.Context(), "../user", "main"); sha != "" {
		t.Fatal(sha)
	}
}

func testAnalysisPollingSQL(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	t.Setenv("LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC", "-1")
	t.Setenv("LOGOS_AGENT_ANALYSIS_REFRESH_DAYS", "30")
	_, err := d.Exec(`UPDATE agent_inference_settings SET mode='local',model=NULL,provider_id=NULL,model_id=NULL,provider_base_url=NULL WHERE id=1;
	 INSERT INTO team_repositories(id,team_id,repo_slug,repo_url,branch,paths,agent_enabled,automatic_workflow_analysis)
	 VALUES(909,42,'Example/ReadOnly','https://github.com/Example/ReadOnly.git','stable','["services/api"]',false,true)`)
	if err != nil {
		t.Fatal(err)
	}
	selected, err := d.inferenceSelection(ctx)
	if err != nil {
		t.Fatal(err)
	}
	links, err := d.analysisLinks(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var link analysisLink
	for _, l := range links {
		if l.ID == 909 {
			link = l
		}
	}
	if link.ID != 909 {
		t.Fatal(links)
	}
	id, err := d.queueAnalysis(ctx, link, nil, selected)
	if err != nil || id == 0 {
		t.Fatal(id, err)
	}
	if again, err := d.queueAnalysis(ctx, link, nil, selected); err != nil || again != 0 {
		t.Fatal(again, err)
	}
	var owned bool
	var task string
	if err := d.QueryRow(`SELECT a.automatically_queued AND a.team_id=42 AND a.team_repository_id=909 AND s.no_push AND NOT s.open_pull_request AND s.priority=10 AND w.ephemeral,s.task FROM agent_sessions s JOIN ai_workflow_analyses a ON a.agent_session_id=s.id JOIN agent_workspaces w ON w.id=s.workspace_id WHERE s.id=$1`, id).Scan(&owned, &task); err != nil || !owned || !strings.Contains(task, "Focus paths (empty means whole tree): services/api") || !strings.Contains(task, `B{"EXERCISE mode?"}`) {
		t.Fatal(owned, task, err)
	}
	base := strings.Repeat("a", 40)
	head := strings.Repeat("b", 40)
	if _, err := d.Exec("UPDATE agent_sessions SET status='failed' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err := d.reconcileAnalyses(ctx); err != nil {
		t.Fatal(err)
	}
	var failure string
	if err := d.QueryRow("SELECT error FROM ai_workflow_analyses WHERE agent_session_id=$1", id).Scan(&failure); err != nil || failure != "agent session ended without ingest" {
		t.Fatal(failure, err)
	}
	var cycle string
	if err := d.QueryRow("UPDATE ai_workflow_analyses SET status='succeeded',commit_sha=$2,finished_at=now()-interval '31 days' WHERE agent_session_id=$1 RETURNING id::text", id, base).Scan(&cycle); err != nil {
		t.Fatal(err)
	}
	nightly, err := d.analysisLinks(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range nightly {
		if l.ID == 909 {
			link = l
		}
	}
	if link.Commit != base || link.SuccessID == 0 {
		t.Fatal(link)
	}
	scope, err := link.scope()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := d.queueAnalysis(ctx, link, &analysisTarget{head, scope, "branch", "0"}, selected); got != 0 || err != nil {
		t.Fatal(got, err)
	}
	if got, err := d.queueAnalysis(ctx, link, &analysisTarget{head, strings.Repeat("0", 64), "branch", cycle}, selected); got != 0 || err != nil {
		t.Fatal(got, err)
	}
	t.Setenv("LOGOS_INTERNAL_SECRET", "test")
	t.Setenv("LOGOS_AGENT_ANALYSIS_NIGHTLY_HOUR_UTC", "3")
	var schedule analysisSchedule
	var checks int
	g := triggerFixture(t, func(r *http.Request) (any, int, bool) {
		if r.URL.Path == "/repos/Example/ReadOnly/git/ref/heads/stable" {
			checks++
			return map[string]any{"ref": "refs/heads/stable", "object": map[string]string{"type": "commit", "sha": head}}, 200, true
		}
		return nil, 0, false
	})
	due := time.Now().UTC().Truncate(24 * time.Hour).Add(3 * time.Hour)
	for _, run := range []struct {
		offset         time.Duration
		queued, checks int
	}{
		{-time.Hour, 0, 0}, {0, 1, 1}, {time.Minute, 0, 1},
	} {
		n, err := schedule.poll(ctx, d, g, due.Add(run.offset))
		if err != nil || n != run.queued || checks != run.checks {
			t.Fatal(run, n, checks, err)
		}
	}
	if err := d.QueryRow(`SELECT agent_session_id FROM ai_workflow_analyses WHERE team_repository_id=909 AND status='queued'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRow("SELECT task FROM agent_sessions WHERE id=$1 AND repo_base_branch='stable' AND trigger_ref LIKE 'workflow-analysis:909:%'", id).Scan(&task); err != nil || !strings.Contains(task, "prepared checkout at commit "+head) {
		t.Fatal(task, err)
	}
	if _, err := d.Exec("UPDATE team_repositories SET automatic_workflow_analysis=false WHERE id=909"); err != nil {
		t.Fatal(err)
	}
	if got, err := d.queueAnalysis(ctx, link, nil, selected); got != 0 || err != nil {
		t.Fatal(got, err)
	}
}
