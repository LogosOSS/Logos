package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func securityDatabase(t *testing.T) database {
	t.Helper()
	dsn := os.Getenv("LOGOS_AGENT_TEST_DSN")
	schemaFile := os.Getenv("LOGOS_AGENT_SECURITY_SCHEMA")
	if dsn == "" || schemaFile == "" {
		t.Skip("requires LOGOS_AGENT_TEST_DSN and a Liquibase security fixture in LOGOS_AGENT_SECURITY_SCHEMA")
	}
	schema, err := os.ReadFile(schemaFile)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	ns := fmt.Sprintf("security_contract_%d", time.Now().UnixNano())
	if _, err = admin.Exec("CREATE SCHEMA " + ns); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Exec("DROP SCHEMA " + ns + " CASCADE"); admin.Close() })
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", ns)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err = db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`CREATE TABLE agent_worker_registry (worker_id text, last_contact timestamptz, ready boolean, resources jsonb);
        CREATE TABLE agent_controls (id int, mode text, mode_reason text, max_parallel int, session_memory_mb int, comments_scanned_at timestamptz, updated_by text, updated_at timestamptz);`); err != nil {
		t.Fatal(err)
	}
	return database{db}
}
func TestSecurityFleetPostgres(t *testing.T) {
	d := securityDatabase(t)
	api := setup(t, d, "/unused")
	ctx := t.Context()
	t.Setenv("LOGOS_AGENT_DEV_MODE", "true")
	t.Setenv("LOGOS_AGENT_AUTH_DISABLED", "true")
	t.Setenv("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID", "24")
	request := func(method, path string, body any, code int) any {
		t.Helper()
		var input io.Reader
		if body != nil {
			input = strings.NewReader(secJSON(body))
		}
		r := httptest.NewRequest(method, path, input)
		if path == "/security/inventory" || path == "/security/scans/trivy" || path == "/security/fleet/summary" {
			r.Header.Set("logos-key", "fixture-intake-key")
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		var doc any
		if err := json.Unmarshal(w.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	post := func(path string, body secMap, code int) secMap { return secObj(request("POST", path, body, code)) }
	get := func(path string) secMap { return secObj(request("GET", path, nil, 200)) }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := d.Exec(q, args...); e != nil {
			t.Fatal(e)
		}
	}
	syncPairs := func() {
		t.Helper()
		if _, err := d.secDo(ctx, func(s *secTransaction) any { return s.syncPairs() }); err != nil {
			t.Fatal(err)
		}
	}
	repo := secMap{"repo_slug": "Example/Fixture", "verification_command": "go test ./..."}
	registered := post("/security/repositories", repo, 201)
	post("/security/repositories", repo, 409)
	now := time.Now().UTC().Truncate(time.Microsecond)
	digest := "sha256:" + strings.Repeat("a", 64)
	host := secMap{"key": " Fleet01 ", "kind": "vm", "display_name": "Fleet 01", "coverage": "ok", "packages": secMap{"demo": "1.0"}, "containers": []any{secMap{"name": "demo", "image_id": digest, "image_ref": "demo:v1"}}}
	host["firewall"] = secMap{"active": true, "rules": []any{secMap{"action": "allow", "source": "192.0.2.21/24", "port": "443"}, secMap{"action": "deny", "port": "443"}}}
	carrier := host["containers"].([]any)[0].(secMap)
	carrier["networks"] = []string{"z", "mesh", "mesh"}
	carrier["published_ports"] = []any{secMap{"container_port": 80, "host_port": 443, "host_ip": "::1"}}
	inventory := secMap{"source": "fixture", "observed_at": now, "complete": true, "hosts": []any{host}, "images": []any{secMap{"image_id": digest, "scan": "scanned"}}}
	if post("/security/inventory", inventory, 200)["added"] != 1.0 || post("/security/inventory", inventory, 200)["unchanged"] != true {
		t.Fatal("inventory replay")
	}
	inventory["observed_at"] = now.Add(-time.Hour)
	post("/security/inventory", inventory, 409)
	inventory["observed_at"] = now.Add(time.Microsecond)
	if post("/security/inventory", inventory, 200)["updated"] != 0.0 {
		t.Fatal("unchanged containers considered changed")
	}
	v := secMap{"VulnerabilityID": "CVE-2025-0001", "Severity": "critical", "PkgName": "demo", "InstalledVersion": "1.0", "FixedVersion": "1.1", "Title": "Synthetic dependency finding", "Description": "The synthetic test dependency has a newer published version."}
	scan := secMap{"image_digest": digest, "repository_id": registered["id"], "scanned_at": now, "report": secMap{"Results": []any{secMap{"Target": "bin/demo", "Vulnerabilities": []any{v, v}}}}}
	r := post("/security/scans/trivy", scan, 200)
	if r["accepted"] != 1.0 || r["stored"] != 1.0 {
		t.Fatal(r)
	}
	if post("/security/scans/trivy", scan, 200)["unchanged"] != true {
		t.Fatal("scan replay")
	}
	scan["scanned_at"] = now.Add(-time.Second)
	if post("/security/scans/trivy", scan, 200)["unchanged"] != true {
		t.Fatal("repository scan rewind")
	}
	delete(scan, "repository_id")
	post("/security/scans/trivy", scan, 409)
	delete(scan, "image_digest")
	scan["host"] = "fleet01"
	post("/security/scans/trivy", scan, 200)
	overview := get("/security")
	if len(secList(overview["incidents"])) != 1 || len(secList(overview["repositories"])) != 1 {
		t.Fatal(overview)
	}
	summary := get("/security/fleet/summary")
	if summary["armed_total"] != 1.0 || secObj(summary["hosts"])["critical"] != 1.0 {
		t.Fatal(summary)
	}
	if got := get("/security/fleet"); len(secList(got["hosts"])) != 1 || len(secList(got["gaps"])) != 0 {
		t.Fatal(got)
	}
	detail := get("/security/fleet/hosts/FLEET01")
	if secObj(detail["host"])["class"] != "critical" || len(secList(detail["findings"])) != 2 {
		t.Fatal(detail)
	}
	request("GET", "/security/fleet/hosts/unknown", nil, 404)
	syncPairs()
	notesPath := "/security/fleet/notes"
	fact := secMap{"image": "index.docker.io/demo:v2", "fact": "This fixture only publishes its service on the loopback interface."}
	saved := post(notesPath, fact, 201)
	if saved["image"] != "docker.io/library/demo" || len(secStrings(saved["hosts"])) != 1 {
		t.Fatal(saved)
	}
	route := fmt.Sprintf("%s/%.0f", notesPath, saved["id"])
	if listed := request("GET", notesPath, nil, 200); len(secList(listed)) != 1 {
		t.Fatal(listed)
	}
	pair := secPair{"CVE-2025-0001", "demo", "1.0"}
	ev, err := d.secDo(ctx, func(s *secTransaction) any { return s.evidence([]secPair{pair}, nil)[pair] })
	if err != nil {
		t.Fatal(err)
	}
	evidence := secObj(ev)
	notes := evidenceNotes(evidence)
	if len(notes) != 1 || len(secStrings(notes[0]["hosts"])) != 1 {
		t.Fatal(notes)
	}
	for _, sub := range evidence["subjects"].([]secMap) {
		for _, h := range sub["hosts"].([]secMap) {
			fw := secObj(h["firewall"])
			rules := secDocs(fw["rules"])
			if len(rules) != 2 || rules[0]["source"] != "192.0.2.0/24" {
				t.Fatal(fw)
			}
			if sub["kind"] == "image" {
				c := h["containers"].([]secMap)[0]
				nets := c["networks"].([]secMap)
				if len(nets) != 2 || nets[0]["name"] != "mesh" || len(secDocs(c["published_ports"])) != 1 {
					t.Fatal(c)
				}
			}
		}
	}
	testRescan(t, d, pair, digest)
	original := secFingerprint(evidence)
	fact["image"] = "other:latest"
	updated := secObj(request("PUT", route, fact, 200))
	if len(secList(updated["hosts"])) != 0 {
		t.Fatal(updated)
	}
	var fingerprint string
	if err = d.QueryRow("SELECT evidence_fingerprint FROM security_fleet_assessments WHERE advisory_id=$1", pair[0]).Scan(&fingerprint); err != nil || fingerprint == original {
		t.Fatal(fingerprint, err)
	}
	request("DELETE", route, nil, 200)
	request("DELETE", route, nil, 404)
	// Four 4000-byte facts exhaust this specific host's budget. A rejected
	// write must roll back, independently scoped hosts remain writable.
	noteByHost := secMap{"host": "fleet01", "fact": strings.Repeat("ü", 2000)}
	for range 4 {
		post(notesPath, noteByHost, 201)
	}
	post(notesPath, secMap{"host": "fleet01", "fact": strings.Repeat("x", 20)}, 409)
	post(notesPath, secMap{"host": "unreported", "fact": strings.Repeat("x", 20)}, 201)
	if listed := request("GET", notesPath, nil, 200); len(secList(listed)) != 5 {
		t.Fatal(listed)
	}
	for _, row := range secDocs(request("GET", notesPath, nil, 200)) {
		request("DELETE", fmt.Sprintf("%s/%.0f", notesPath, row["id"]), nil, 200)
	}

	var id int64
	if e := d.QueryRow("SELECT id FROM security_fleet_assessments").Scan(&id); e != nil {
		t.Fatal(e)
	}
	base := fmt.Sprintf("/security/fleet/assessments/%d/", id)
	reason := "The synthetic package is present only in tests."
	post(base+"override", secMap{"rating": "low", "reason": reason}, 200)
	syncPairs()
	if get("/security/fleet/summary")["armed_total"] != 0.0 {
		t.Fatal("override did not persist across identical evidence")
	}
	request("DELETE", base+"override", nil, 200)
	request("DELETE", base+"override", nil, 409)
	question := "Where is the synthetic dependency enabled?"
	exec("UPDATE security_fleet_assessments SET report=$1::jsonb WHERE id=$2", secJSON(secMap{"questions": []any{secMap{"question": question, "hosts": []string{"fleet01"}}}}), id)
	post(base+"answers", secMap{"question": reason, "answer": reason}, 422)
	post(base+"answers", secMap{"question": question, "answer": reason}, 200)
	events := request("GET", base+"events", nil, 200)
	if len(secList(events)) != 3 {
		t.Fatal(events)
	}
	exec(`INSERT INTO agent_controls (id,mode,max_parallel) VALUES(1,'running',1);
        INSERT INTO agent_worker_registry VALUES ('worker',now(),true,'{"session_memory_mb":1024,"budget_mb":4096}');
        INSERT INTO agent_sessions (status,trigger_kind) VALUES ('queued','security-fleet')`)
	if e := api.queueFleet(ctx, d); e != nil {
		t.Fatal(e)
	}
	var count int
	if e := d.QueryRow("SELECT count(*) FROM agent_sessions").Scan(&count); e != nil || count != 1 {
		t.Fatal("queued beyond operator ceiling", count, e)
	}
	exec("UPDATE agent_sessions SET status='running' WHERE trigger_kind='security-fleet'")
	if e := api.queueFleet(ctx, d); e != nil {
		t.Fatal(e)
	}
	var sid int64
	var fp, task string
	if e := d.QueryRow("SELECT s.id,s.task,a.claimed_fingerprint FROM agent_sessions s JOIN security_fleet_assessments a ON a.session_id=s.id WHERE s.no_push AND NOT s.open_pull_request").Scan(&sid, &task, &fp); e != nil || len(fp) != 64 || !strings.Contains(task, "fleet01") {
		t.Fatal(sid, fp, e)
	}
	root := t.TempDir()
	state := t.TempDir()
	t.Setenv("LOGOS_AGENT_ARTIFACT_ROOT", root)
	t.Setenv("LOGOS_AGENT_STATE_ROOT", state)
	put := func(dir, filename string, session int64, doc secMap) {
		folder := filepath.Join(dir, fmt.Sprint(session))
		os.MkdirAll(folder, 0700)
		if e := os.WriteFile(filepath.Join(folder, filename), []byte(secJSON(doc)), 0600); e != nil {
			t.Fatal(e)
		}
	}
	sha := strings.Repeat("a", 40)
	put(state, "checkout_baseline.json", sid, secMap{"checkout_sha": sha})
	item := secMap{"assessment_id": id, "rating": "relevant", "rationale": "This synthetic package is installed and the supplied test evidence confirms its use.", "recommended_action": reason, "affected_hosts": []string{"fleet01"}, "commit_sha": sha}
	put(root, "fleet-assessment.json", sid, secMap{"items": []any{item}})
	exec("UPDATE agent_sessions SET status='succeeded' WHERE id=$1", sid)
	if e := api.reconcileFleet(ctx, d); e != nil {
		t.Fatal(e)
	}
	syncPairs()
	if get("/security/fleet/summary")["armed_total"] != 0.0 {
		t.Fatal("completed fleet report not applied")
	}
	incident := secMap{"advisory_id": "cve-2025-0001", "title": "Updated synthetic assessment", "source_url": "https://example.test/notice", "severity": "critical", "known_exploited": true, "summary": reason, "importance": reason}
	manual := post("/security/incidents", incident, 201)
	if manual["manual_override"] != true {
		t.Fatal(manual)
	}
	exec(sqlEnsureAssessments)
	rows, e := d.secRead(ctx, sqlDueAssessments, nil)
	if e != nil || len(rows) != 1 {
		t.Fatal(rows, e)
	}
	if e = api.queueAssessment(ctx, d, rows[0]); e != nil {
		t.Fatal(e)
	}
	if e = api.queueAssessment(ctx, d, rows[0]); e != nil {
		t.Fatal(e)
	}
	var assessment int64
	if e = d.QueryRow("SELECT id,session_id FROM security_assessments").Scan(&assessment, &sid); e != nil {
		t.Fatal(e)
	}
	base = fmt.Sprintf("/security/assessments/%d/", assessment)
	post(base+"actions", secMap{"action": "resolve", "reason": reason}, 409)
	rep := secMap{"outcome": "not_affected", "commit_sha": sha, "rationale": reason, "evidence": []any{secMap{"path": "go.mod", "finding": reason}}, "recommended_action": reason, "action": "none"}
	put(root, "security-assessment.json", sid, rep)
	put(state, "checkout_baseline.json", sid, secMap{"checkout_sha": sha})
	exec("UPDATE agent_sessions SET status='succeeded' WHERE id=$1", sid)
	if e = api.reconcileSecurity(ctx, d); e != nil {
		t.Fatal(e)
	}
	events = request("GET", base+"events", nil, 200)
	if len(secList(events)) != 2 || secObj(secList(events)[0])["status"] != "not_affected" {
		t.Fatal(events)
	}
	post(base+"actions", secMap{"action": "resolve", "reason": reason}, 200)
	post(base+"actions", secMap{"action": "recheck", "reason": reason}, 200)
	inventory["hosts"] = []any{}
	inventory["observed_at"] = now.Add(time.Second)
	post("/security/inventory", inventory, 200)
	if len(secList(get("/security/fleet")["removed"])) != 1 {
		t.Fatal("retained host missing")
	}
	for _, day := range []int{1, 32, 93} {
		if _, e = d.secDo(ctx, func(s *secTransaction) any { s.cleanupFleet(now.AddDate(0, 0, day)); return nil }); e != nil {
			t.Fatal(e)
		}
	}
	request("GET", "/security/fleet/hosts/fleet01", nil, 404)
	request("GET", fmt.Sprintf("/security/fleet/assessments/%d/events", id), nil, 404)
	testRemediationStates(t, api, d, assessment, sid)
}
func TestSecurityFeedCursorAndOrigins(t *testing.T) {
	d := securityDatabase(t)
	api := setup(t, d, "/unused")
	t.Setenv("LOGOS_AGENT_GITHUB_TOKEN", "test-credential")
	calls := 0
	fail := true
	api.github.client = &http.Client{Transport: ghRoundTrip(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		var raw string
		switch r.URL.Host {
		case "api.github.com":
			if r.Header.Get("Authorization") != "Bearer test-credential" || r.URL.Path != "/advisories" {
				t.Fatal(r.URL)
			}
			calls++
			if fail {
				return nil, fmt.Errorf("synthetic feed offline")
			}
			if r.URL.Query().Get("after") == "" {
				h.Set("Link", `<https://irrelevant.example/next?after=abc>; rel="next"`)
				raw = `[{"severity":"critical","ghsa_id":"GHSA-aaaaaaaaaaa","summary":"A synthetic critical advisory","description":"The synthetic project published a maintenance update.","html_url":"https://github.com/advisories/GHSA-aaaaaaaaaaa"}]`
			} else {
				raw = "[]"
			}
		case "www.cisa.gov":
			if r.Header.Get("Authorization") != "" {
				t.Fatal("credential in CISA request")
			}
			raw = `{"vulnerabilities":[]}`
		default:
			t.Fatalf("unexpected destination %v", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw)), Header: h}, nil
	})}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if e := api.pollFeeds(ctx, d, now); e != nil {
		t.Fatal(e)
	}
	var cursor time.Time
	if e := d.QueryRow("SELECT retry_since FROM security_feed_state WHERE name='github'").Scan(&cursor); e != nil {
		t.Fatal(e)
	}
	fail = false
	if e := api.pollFeeds(ctx, d, now.Add(8*24*time.Hour)); e != nil {
		t.Fatal(e)
	}
	var success time.Time
	var pending *time.Time
	if e := d.QueryRow("SELECT last_success,retry_since FROM security_feed_state WHERE name='github'").Scan(&success, &pending); e != nil || pending != nil || cursor.After(now) {
		t.Fatal(success, pending, e)
	}
	if calls != 3 {
		t.Fatal("GitHub pages", calls)
	}
}

func testRemediationStates(t *testing.T, api *agentAPI, d database, id, sid int64) {
	t.Helper()
	calls := 0
	api.github = *triggerFixture(t, func(r *http.Request) (any, int, bool) {
		calls++
		switch strings.ToLower(r.URL.Path) {
		case "/repos/example/fixture/pulls/4":
			return secMap{"merged": true, "state": "closed"}, 200, true
		case "/repos/example/fixture/pulls/5":
			return secMap{"merged": false, "state": "closed"}, 200, true
		default:
			t.Fatal("unexpected lookup", r.URL.Path)
		}
		return nil, 0, false
	})
	const prefix = "https://github.com/example/fixture/pull/"
	for _, tc := range []struct{ status, link, want string }{
		{"running", "", "remediating"},
		{"failed", "", "failed"},
		{"succeeded", "", "action_required"},
		{"succeeded", "https://github.com/other/fixture/pull/4", "failed"},
		{"succeeded", prefix + "4", "awaiting_deployment"},
		{"succeeded", prefix + "5", "action_required"},
	} {
		if _, err := d.Exec("UPDATE security_assessments SET session_id=$1,status='remediating',pr_url=NULL WHERE id=$2", sid, id); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec("UPDATE agent_sessions SET status=$1,pr_url=$2 WHERE id=$3", tc.status, tc.link, sid); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := api.reconcileSecurity(t.Context(), d); err != nil {
				t.Fatal(err)
			}
		}
		var status string
		if err := d.QueryRow("SELECT status FROM security_assessments WHERE id=$1", id).Scan(&status); err != nil || status != tc.want {
			t.Fatal(tc, status, err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestUpstreamEvidenceIsBoundedAndDeduplicated(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	api.github = *triggerFixture(t, func(r *http.Request) (any, int, bool) {
		switch r.URL.Path {
		case "/repos/example/demo/releases/latest":
			return secMap{"tag_name": "v1", "body": strings.Repeat("x", 9100)}, 200, true
		case "/repos/example/missing/releases/latest":
			return nil, 404, true
		case "/advisories/GHSA-abcd-efgh-ijkl":
			return secMap{"withdrawn_at": "2026-01-01"}, 200, true
		default:
			t.Fatal(r.URL.Path)
		}
		return nil, 0, false
	})
	incident := secMap{"upstream_repositories": []any{"example/demo", "invalid", "example/missing"}, "source_data": secMap{"ghsa_id": "GHSA-abcd-efgh-ijkl"}}
	rows := api.upstream(t.Context(), incident, secMap{"upstream_repositories": []any{"example/demo"}})
	if len(rows) != 3 || rows[0]["tag"] != "v1" || len(secString(rows[0]["notes"])) != 8000 || rows[1]["error"] == nil || rows[2]["withdrawn_at"] != "2026-01-01" {
		t.Fatalf("unexpected evidence for %d sources", len(rows))
	}
}

func TestSecurityPollerCompletesDatabasePassAndDrainsOnShutdown(t *testing.T) {
	d := securityDatabase(t)
	api := setup(t, d, "/unused")
	t.Setenv("LOGOS_AGENT_SECURITY_ENABLED", "true")
	t.Setenv("LOGOS_AGENT_SECURITY_FEEDS_ENABLED", "false")
	t.Setenv("LOGOS_AGENT_TRIGGERS_ENABLED", "false")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stop := api.background(ctx, d)
	defer stop()
	for {
		api.securityState.mu.Lock()
		pass, problem := api.securityState.lastPass, api.securityState.lastError
		api.securityState.mu.Unlock()
		if problem != "" {
			t.Fatal(problem)
		}
		if pass != nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	stop()
	if api.securityState.polling {
		t.Fatal("poller still running after shutdown")
	}
}

func testRescan(t *testing.T, d database, pair secPair, digest string) {
	t.Helper()
	ctx := t.Context()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	s := &secTransaction{tx: tx, ctx: ctx}
	target := func(name string) {
		t.Helper()
		if _, err := tx.Exec(`UPDATE security_fleet_findings SET target=$1 WHERE subject_kind='image'`, name); err != nil {
			t.Fatal(err)
		}
	}
	target("demo@" + digest + " (distribution 1)")
	evidence := s.evidence([]secPair{pair}, nil)[pair]
	old, newFP := rawFingerprint(evidence), secFingerprint(evidence)
	if old == newFP || s.err != nil {
		t.Fatal("missing image target", s.err)
	}
	if _, err = tx.Exec(`UPDATE security_fleet_assessments SET status='rated',evidence_fingerprint=$1,
        rated_fingerprint=$1, claimed_fingerprint='superseded',override='{}',updated_at='2025-01-01'`, old); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		if n := s.syncPairs(); n != 0 || s.err != nil {
			t.Fatal(n, s.err)
		}
		var ok bool
		if err := tx.QueryRow(`SELECT status='rated' AND evidence_fingerprint=$1 AND rated_fingerprint=$1
            AND claimed_fingerprint='superseded' AND override IS NOT NULL AND updated_at='2025-01-01' FROM security_fleet_assessments`, newFP).Scan(&ok); err != nil || !ok {
			t.Fatal("rating, claim, override or retry clock changed", err)
		}
	}
	check()
	target("inventory/" + digest + ".cdx.json (distribution 1)")
	check()
	target("inventory/" + digest + ".cdx.json (distribution 2)")
	if n := s.syncPairs(); n != 1 || s.err != nil {
		t.Fatal("changed distribution was ignored", n, s.err)
	}
}

func TestFleetQueuePriorities(t *testing.T) {
	d := securityDatabase(t)
	ctx := t.Context()
	t.Setenv("LOGOS_AGENT_FLEET_ASSESS_SEVERITIES", "CRITICAL,HIGH")
	exec := func(q string) {
		t.Helper()
		if _, err := d.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`ALTER TABLE agent_sessions ADD COLUMN IF NOT EXISTS model text, ADD COLUMN IF NOT EXISTS branch_name text,
            ADD COLUMN IF NOT EXISTS memory_override_mb integer, ADD COLUMN IF NOT EXISTS inference_provider_id integer,
            ADD COLUMN IF NOT EXISTS inference_model_id integer, ADD COLUMN IF NOT EXISTS created_at timestamptz DEFAULT now(),
            ADD COLUMN IF NOT EXISTS reply_target jsonb, ADD COLUMN IF NOT EXISTS reaction_target jsonb;
        INSERT INTO security_fleet_sources(source) VALUES ('fixture');
        INSERT INTO security_fleet_hosts(key,source,kind,display_name) VALUES ('host','fixture','vm','Host');
        INSERT INTO security_fleet_containers(host_key,name,image_id)
            VALUES ('host','first','one'), ('host','second','two');
        INSERT INTO security_fleet_findings(subject_kind,subject_key,advisory_id,package,installed_version,severity)
            VALUES ('image','one','shared','package','1','HIGH'),
                   ('image','two','shared','package','1','CRITICAL'),
                   ('host','host','host-only','package','1','CRITICAL'),
                   ('image','one','normal','package','1','HIGH'),
                   ('image','one','other','package','1','HIGH'),
                   ('image','two','manual','package','1','HIGH');`)
	fill := func(ceiling, want int) {
		t.Helper()
		_, err := d.secDo(ctx, func(s *secTransaction) any {
			s.syncPairs()
			batches := s.dueBatches(ceiling)
			if len(batches) != want {
				t.Errorf("got %d batches, want %d", len(batches), want)
			}
			for _, batch := range batches {
				s.queueBatch(batch)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check := func(advisory string, id, priority int, reason string) {
		t.Helper()
		var match bool
		err := d.QueryRow(`SELECT s.id=$2 AND s.priority=$3 AND s.priority_reason=$4 FROM agent_sessions s
            JOIN security_fleet_assessments a ON a.session_id=s.id WHERE a.advisory_id=$1`,
			advisory, id, priority, reason).Scan(&match)
		if err != nil || !match {
			t.Fatalf("unexpected session for %s, expected %d at priority %d: %v", advisory, id, priority, err)
		}
	}
	next := func(want int) {
		t.Helper()
		raw, err := d.peek(ctx, nil)
		var row struct{ ID int }
		if err != nil || json.Unmarshal(raw, &row) != nil || row.ID != want {
			t.Fatalf("next session: %s, want %d: %v", raw, want, err)
		}
	}

	// Only the second image has the critical finding. The shared pair still gets its own first slot.
	fill(1, 1)
	check("shared", 1, 90, "Critical fleet security assessment")
	fill(1, 0)
	exec("UPDATE agent_sessions SET status='running' WHERE id=1")
	fill(3, 3)
	check("host-only", 2, 90, "Critical fleet security assessment")
	check("normal", 3, 75, "Fleet security assessment")
	check("other", 3, 75, "Fleet security assessment")
	check("manual", 4, 75, "Fleet security assessment")
	next(2)

	// The full waiting queue still tracks severity, including mixed batches.
	exec(`UPDATE agent_sessions SET created_at='2025-01-01'::timestamptz + id*interval '1 second';
        UPDATE agent_sessions SET priority_reason='moved in queue' WHERE id=4;
        UPDATE security_fleet_findings SET severity=CASE WHEN advisory_id IN ('normal','manual') THEN 'CRITICAL' ELSE 'HIGH' END;`)
	fill(3, 0)
	check("shared", 1, 90, "Critical fleet security assessment")
	check("host-only", 2, 75, "Fleet security assessment")
	check("other", 3, 90, "Critical fleet security assessment")
	check("manual", 4, 75, "moved in queue")
	next(3)
	exec("UPDATE security_fleet_findings SET severity='HIGH' WHERE advisory_id='normal'")
	fill(3, 0)
	next(2)
}
