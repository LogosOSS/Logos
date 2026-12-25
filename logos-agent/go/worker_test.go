package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	fixtureWorker = "runner"
	fixtureKey    = "fixture-worker-key-of-32-characters"
	fixtureID     = "9a712058-e019-4304-bd88-3e93df2cf270"
)

type fixtureStore struct{ check error }

func (s fixtureStore) operatorRetry(context.Context, int64, string) (int64, error) { return 1, s.check }
func (s fixtureStore) queueManual(context.Context, manualSession, string) (int64, error) {
	return 1, s.check
}
func (s fixtureStore) moveSession(context.Context, int64, string, string) error { return s.check }
func (s fixtureStore) sessionCounts(context.Context) (map[string]int, error) {
	return map[string]int{}, s.check
}
func (s fixtureStore) runner(context.Context) (*runnerStatus, error)              { return nil, s.check }
func (s fixtureStore) saveControls(context.Context, controlsUpdate, string) error { return s.check }
func (s fixtureStore) loadInstructions(context.Context) (instructionView, error) {
	return defaultInstructions(), s.check
}
func (s fixtureStore) storeInstructions(context.Context, instructionUpdate, string) error {
	return s.check
}
func (s fixtureStore) localModels(context.Context) localPolicy {
	return localPolicy{Offered: []string{}}
}
func (s fixtureStore) cloudChoices(context.Context) ([]cloudChoice, error) {
	return []cloudChoice{}, s.check
}
func (s fixtureStore) inferenceSelection(context.Context) (selection, error) {
	return selection{Mode: "local"}, s.check
}
func (s fixtureStore) saveSelection(context.Context, selection, string) error { return s.check }
func (s fixtureStore) workspaces(context.Context) ([]workspace, error)        { return []workspace{}, s.check }
func (s fixtureStore) createWorkspace(_ context.Context, name, branch, by string) (workspace, error) {
	return workspace{Name: name, BaseBranch: branch, CreatedBy: by}, s.check
}
func (s fixtureStore) repositories(context.Context) (json.RawMessage, error) {
	return json.RawMessage("[]"), s.check
}
func (s fixtureStore) deleteWorkspace(context.Context, int64) error { return s.check }
func (s fixtureStore) summaries(context.Context, *int64, string, *int64, int64) ([]json.RawMessage, error) {
	return []json.RawMessage{}, s.check
}
func (s fixtureStore) cancelQueued(context.Context, int64) (bool, error) { return true, s.check }
func (s fixtureStore) workerRead(context.Context, string, string, map[string]any) (json.RawMessage, error) {
	return json.RawMessage("null"), s.check
}

func (s fixtureStore) write(context.Context, string, workerWrite) (json.RawMessage, int64, error) {
	return json.RawMessage("null"), 0, s.check
}

func (s fixtureStore) session(ctx context.Context, id int64) (sessionRef, error) {
	if id != 7 && id != 8 {
		return sessionRef{}, sql.ErrNoRows
	}
	owner := ""
	if id == 8 {
		owner = fixtureWorker
	}
	return sessionRef{Owner: owner, Status: "running"}, s.check
}
func (s fixtureStore) workerReady(context.Context, string) (bool, error) { return true, s.check }
func (s fixtureStore) events(ctx context.Context, id, after, limit int64) ([]event, error) {
	return []event{}, s.check
}

func (s fixtureStore) role(context.Context, string) (string, error) { return "logos_admin", s.check }

func (s fixtureStore) heartbeat(ctx context.Context, w identity, body heartbeat) (time.Time, error) {
	return time.Unix(1600000000, 0).UTC(), s.check
}

func (s fixtureStore) pendingVolumes(_ context.Context, after int64) ([]volumeCleanup, error) {
	if after >= 1 {
		return []volumeCleanup{}, s.check
	}
	return []volumeCleanup{{ID: 1, VolumeName: "logos_agent_ws_test", CacheName: "logos_agent_cache_test"}}, s.check
}

func (s fixtureStore) removeVolume(context.Context, int64) error { return s.check }

func (s fixtureStore) PingContext(context.Context) error { return s.check }
func (s fixtureStore) registered(ctx context.Context, w, env, id string) (bool, error) {
	return w == fixtureWorker && env == "test" && id == fixtureID, s.check
}
func (s fixtureStore) grant(ctx context.Context, w string, id int64) (egressGrant, error) {
	if w != fixtureWorker || id != 7 {
		return egressGrant{}, sql.ErrNoRows
	}
	return egressGrant{Status: "running", Hosts: []string{"example.invalid"}}, s.check
}

func setup(t *testing.T, data store, sockets string) *agentAPI {
	t.Helper()
	t.Setenv("LOGOS_AGENT_ENVIRONMENT", "test")
	t.Setenv("LOGOS_INTERNAL_SECRET", "core-secret")
	file := filepath.Join(t.TempDir(), "keys")
	t.Setenv("LOGOS_AGENT_WORKER_KEYS_FILE", file)
	if err := os.WriteFile(file, []byte(fmt.Sprintf(`{"runner":"%x"}`, sha256.Sum256([]byte(fixtureKey)))), 0600); err != nil {
		t.Fatal(err)
	}
	api := newAPI(data, sockets)
	t.Cleanup(api.close)
	return api
}

func request(path, body string) *http.Request {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("X-Logos-Worker", fixtureWorker)
	req.Header.Set("X-Logos-Environment", "test")
	req.Header.Set("X-Logos-Installation", fixtureID)
	req.Header.Set("Authorization", "Bearer "+fixtureKey)
	return req
}

func TestInstallationAndSessionOwnership(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	const path = "/worker/v1/store/egress_grant"
	for _, tc := range []struct {
		body, header, value string
		status              int
	}{
		{`{"session_id":7}`, "", "", 200}, {`{"session_id":"7"}`, "", "", 200},
		{`{"session_id":8}`, "", "", 404}, {`{"session_id":7,"extra":true}`, "", "", 422},
		{`{"session_id":7}`, "Authorization", "Bearer old", 401},
		{`{"session_id":7}`, "X-Logos-Environment", "prod", 401},
		{`{"session_id":7}`, "X-Logos-Installation", "bad", 401},
		{`{"session_id":7}`, "X-Logos-Installation", "00000000-0000-0000-0000-000000000000", 409},
	} {
		req := request(path, tc.body)
		if tc.header != "" {
			req.Header.Set(tc.header, tc.value)
		}
		out := httptest.NewRecorder()
		api.ServeHTTP(out, req)
		if out.Code != tc.status {
			t.Errorf("%s %s: got %d: %s", tc.header, tc.body, out.Code, out.Body.String())
		}
	}
	if err := os.WriteFile(os.Getenv("LOGOS_AGENT_WORKER_KEYS_FILE"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	out := httptest.NewRecorder()
	api.ServeHTTP(out, request(path, `{"session_id":7}`))
	if out.Code != 401 {
		t.Fatal("withdrawn worker credential accepted")
	}
}

func TestGatewaySocketAndHeaderContract(t *testing.T) {
	// A short Unix socket path fits the platform sockaddr_un limit.
	dir, err := os.MkdirTemp("", "agent-uds-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	api := setup(t, fixtureStore{}, dir)
	const cloudGrant = "Bearer AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	for _, mode := range []string{"cloud", "local"} {
		sub := filepath.Join(dir, "logos-agent-"+mode)
		if err := os.Mkdir(sub, 0700); err != nil {
			t.Fatal(err)
		}
		listener, err := net.Listen("unix", filepath.Join(sub, "gateway.sock"))
		if err != nil {
			t.Fatal(err)
		}
		server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got, err := io.ReadAll(r.Body)
			if err != nil || string(got) != "payload" || r.URL.RequestURI() != "/v1/messages?a=1&a=2" {
				t.Errorf("unexpected model request: %s %s %v", r.URL, got, err)
			}
			auth := ""
			if mode == "cloud" {
				auth = cloudGrant
			}
			if r.Header.Get("Authorization") != auth || r.Header.Get("X-Logos-Worker-Proof") != "Bearer core-secret" ||
				r.Header.Get("X-Logos-Worker-Address") != "c784:6d5:4b7d:d644:c5d9:a329:43c1:fae6" ||
				r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("X-Logos-Session-Grant") != "" {
				t.Errorf("unexpected selected model headers %v", r.Header)
			}
			w.Header().Set("Request-Id", "fixture")
			w.Header().Set("Authorization", "private")
			w.WriteHeader(202)
			io.WriteString(w, "data: done\n\n")
		})}
		go server.Serve(listener)
		req := request("/worker/v1/model/"+mode+"/v1/messages?a=1&a=2", "payload")
		req.Header.Set("X-Logos-Worker-Address", "172.22.0.8")
		req.Header.Set("X-Logos-Session-Grant", cloudGrant)
		req.Header.Set("X-Forwarded-For", "untrusted")
		out := httptest.NewRecorder()
		api.ServeHTTP(out, req)
		server.Close()
		if out.Code != 202 || out.Body.String() != "data: done\n\n" || out.Header().Get("Request-Id") != "fixture" || out.Header().Get("Authorization") != "" {
			t.Errorf("bad response %d %q %v", out.Code, out.Body, out.Header())
		}
	}
}

func TestHealthReportsDatabaseAvailability(t *testing.T) {
	api := setup(t, fixtureStore{errors.New("database down")}, "/unused")
	out := httptest.NewRecorder()
	api.ServeHTTP(out, httptest.NewRequest("GET", "/health", nil))
	var body struct {
		Status   string
		Database bool
	}
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &body) != nil || body.Status != "degraded" || body.Database {
		t.Fatal(out.Body)
	}
}

func TestAgentAPIServesAndDrains(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, listener) }()
	client := http.Client{Timeout: time.Second}
	response, err := client.Get("http://" + listener.Addr().String() + "/unknown")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 404 {
		t.Fatal(response.Status)
	}
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server did not stop after shutdown")
	}
}

func TestModelRouteRestrictionsAndUnavailableGateway(t *testing.T) {
	api := setup(t, fixtureStore{}, "/missing-gateway-fixture")
	for _, step := range []struct {
		path, method, peer, grant, secret string
		status                            int
	}{
		{"/worker/v1/model/local/v1/models", "CONNECT", "127.0.0.1", "", "core", 405},
		{"/worker/v1/model/unknown/v1/models", "POST", "127.0.0.1", "", "core", 422},
		{"/worker/v1/model/local/v1/../bad", "POST", "127.0.0.1", "", "core", 404},
		{"/worker/v1/model/cloud/v1/models", "GET", "127.0.0.1", "", "core", 404},
		{"/worker/v1/model/local/v1/models", "GET", "not-ip", "", "core", 400},
		{"/worker/v1/model/cloud/v1/messages", "POST", "127.0.0.1", "missing", "core", 403},
		{"/worker/v1/model/local/v1/models", "GET", "127.0.0.1", "", "", 503},
		{"/worker/v1/model/local/v1/models", "GET", "127.0.0.1", "", "core", 502},
		{"/worker/v1/store/egress_grant", "GET", "127.0.0.1", "", "core", 405},
		{"/worker/v1/volumes/pending", "POST", "127.0.0.1", "", "core", 200},
		{"/worker/v1/volumes/7/removed", "POST", "127.0.0.1", "", "core", 200},
		{"/worker/v1/volumes/bad/removed", "POST", "127.0.0.1", "", "core", 422},
	} {
		t.Setenv("LOGOS_INTERNAL_SECRET", step.secret)
		req := request(step.path, "")
		req.Method = step.method
		req.Header.Set("X-Logos-Worker-Address", step.peer)
		req.Header.Set("X-Logos-Session-Grant", step.grant)
		out := httptest.NewRecorder()
		api.ServeHTTP(out, req)
		if out.Code != step.status {
			t.Errorf("%s %s => %d, want %d", step.method, step.path, out.Code, step.status)
		}
	}
}

func TestPendingVolumesAfter(t *testing.T) {
	api := setup(t, fixtureStore{}, "/unused")
	for _, tc := range []struct {
		body   string
		status int
		rows   int
	}{
		{`{}`, 200, 1}, {`{"after":0}`, 200, 1}, {`{"after":1}`, 200, 0},
		{`{"after":null}`, 422, 0}, {`null`, 422, 0}, {`{"after":-1}`, 422, 0}, {`{"after":1.5}`, 422, 0}, {`{} {}`, 422, 0},
	} {
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("/worker/v1/volumes/pending", tc.body))
		var rows []volumeCleanup
		if w.Code != tc.status || (tc.status == 200 && (json.Unmarshal(w.Body.Bytes(), &rows) != nil || len(rows) != tc.rows)) {
			t.Errorf("%s got %d %s", tc.body, w.Code, w.Body)
		}
	}
}

func TestExistingDatabaseGrantsAndWorkerBinding(t *testing.T) {
	dsn := os.Getenv("LOGOS_AGENT_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_AGENT_TEST_DSN to run PostgreSQL contracts")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Temp tables share one connection and never modify the caller's schema.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	_, err = db.Exec(`CREATE TEMP TABLE agent_worker_registry(worker_id text, environment text, installation_id uuid,
		singleton bool PRIMARY KEY DEFAULT true, last_contact timestamptz, ready bool, resources jsonb);
		CREATE TEMP TABLE agent_worker_cleanup(id bigint, volume_name text, cache_name text);
		INSERT INTO agent_worker_cleanup SELECT id, 'logos_agent_ws_'||id, 'logos_agent_cache_'||id FROM generate_series(103,1,-1) AS id;
		CREATE TEMP TABLE agent_sessions(id bigint, worker_id text, status text, egress_token_hash text,
		    team_repository_id bigint, repo_slug text,pr_url text);
		CREATE TEMP TABLE team_repositories(id bigint, agent_enabled bool, repo_slug text,
		    agent_egress_hosts jsonb, agent_egress_unrestricted bool, agent_may_comment bool);
		INSERT INTO agent_worker_registry(worker_id,environment,installation_id) VALUES ('worker','dev','11111111-2222-4333-8444-555555555555');
		INSERT INTO team_repositories VALUES (1,true,'owner/project','["packages.example"]',false,true);
		INSERT INTO agent_sessions(id,worker_id,status,egress_token_hash,team_repository_id,repo_slug) VALUES (1,'worker','running','digest',1,'Owner/Project');`)
	if err != nil {
		t.Fatal(err)
	}
	storage := database{db}
	ctx := t.Context()
	volumes, err := storage.pendingVolumes(ctx, 0)
	if err != nil || len(volumes) != 100 || volumes[0].ID != 1 || volumes[99].ID != 100 {
		t.Fatalf("cleanup queue: %v %v", volumes, err)
	}
	volumes, err = storage.pendingVolumes(ctx, volumes[99].ID)
	if err != nil || len(volumes) != 3 || volumes[0].ID != 101 || volumes[2].ID != 103 {
		t.Fatalf("cleanup queue tail: %v %v", volumes, err)
	}
	for range 2 {
		if err := storage.removeVolume(ctx, 1); err != nil {
			t.Fatal(err)
		}
	}
	volumes, err = storage.pendingVolumes(ctx, 0)
	if err != nil || len(volumes) != 100 || volumes[0].ID != 2 || volumes[99].CacheName != "logos_agent_cache_101" {
		t.Fatalf("acknowledged queue: %v %v", volumes, err)
	}
	id := "11111111-2222-4333-8444-555555555555"
	ready := true
	body := heartbeat{Ready: &ready, Resources: resources{CloudRelay: true}}
	owner := identity{"worker", "dev", id}
	if _, err := storage.heartbeat(ctx, identity{"other", "dev", id}, body); !errors.Is(err, errDifferentWorker) {
		t.Fatalf("bound registry changed owner: %v", err)
	}
	if _, err := db.Exec("INSERT INTO agent_sessions(id,status) VALUES(2,'running')"); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.heartbeat(ctx, owner, body); !errors.Is(err, errLocalJobs) {
		t.Fatalf("legacy session was not drained: %v", err)
	}
	if _, err := db.Exec("DELETE FROM agent_sessions WHERE id=2"); err != nil {
		t.Fatal(err)
	}
	if contact, err := storage.heartbeat(ctx, owner, body); err != nil || contact.IsZero() {
		t.Fatalf("register: %s %v", contact, err)
	}
	for _, step := range []struct {
		worker, environment string
		bound               bool
	}{
		{"worker", "dev", true}, {"worker", "prod", false}, {"other", "dev", false},
	} {
		got, err := storage.registered(ctx, step.worker, step.environment, id)
		if err != nil || got != step.bound {
			t.Fatalf("registry %s/%s: %t,%v", step.environment, step.worker, got, err)
		}
	}
	testLiveRepositoryGrants(t, storage)
	testSessionQueries(t, storage)
}

func testLiveRepositoryGrants(t *testing.T, d database) {
	t.Helper()
	ctx := t.Context()
	if _, err := d.grant(ctx, "other", 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("cross-worker grant: %v", err)
	}
	listed := []string{"packages.example"}
	for _, step := range []struct {
		query                    string
		hosts                    []string
		unrestricted, mayComment bool
	}{
		{"SELECT 1", listed, false, true},
		{"UPDATE team_repositories SET agent_egress_unrestricted=true WHERE id=1", listed, true, true},
		{"UPDATE team_repositories SET agent_may_comment=false WHERE id=1", listed, true, false},
		{"UPDATE team_repositories SET agent_may_comment=true,repo_slug='owner/other' WHERE id=1", []string{}, false, false},
		{"UPDATE team_repositories SET repo_slug='owner/project',agent_enabled=false WHERE id=1", []string{}, false, false},
	} {
		if _, err := d.Exec(step.query); err != nil {
			t.Fatal(err)
		}
		grant, err := d.grant(ctx, "worker", 1)
		if err != nil || grant.Status != "running" || grant.TokenHash == nil || *grant.TokenHash != "digest" ||
			grant.Unrestricted != step.unrestricted || !reflect.DeepEqual(grant.Hosts, step.hosts) {
			t.Errorf("%s: grant %#v: %v", step.query, grant, err)
		}
		raw, err := d.workerRead(ctx, "worker", "sandbox_permissions", map[string]any{
			"link_id": json.Number("1"), "repo_slug": "Owner/Project",
		})
		if err != nil {
			t.Fatal(err)
		}
		var permissions map[string]any
		if err := json.Unmarshal(raw, &permissions); err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(permissions)
		want, _ := json.Marshal(map[string]any{
			"agent_egress_hosts": step.hosts, "agent_egress_unrestricted": step.unrestricted, "agent_may_comment": step.mayComment,
		})
		if string(got) != string(want) {
			t.Errorf("%s: sandbox permissions %s, want %s", step.query, got, want)
		}
	}
}
