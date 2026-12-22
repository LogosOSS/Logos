package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }
func response(code int, data any) *http.Response {
	b, _ := json.Marshal(data)
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(b))}
}

func TestCoreRejectsUntrustedOriginsAndRotatesCredentialsWithoutDuplicatingWrites(t *testing.T) {
	for _, raw := range []string{"http://test.invalid/api", "https://u@core.invalid", "https://core.invalid/?q=1", "https://core.invalid/#x"} {
		if _, err := coreURL(raw); err == nil {
			t.Fatalf("invalid Core URL accepted: %s", raw)
		}
	}
	u, _ := coreURL("https://core.invalid/api")
	dir := t.TempDir()
	id, lock, err := acquireIdentity(dir, u.String(), "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := acquireIdentity(dir, u.String(), "test"); err == nil {
		t.Fatal("overlapping identity lock")
	}
	lock.Close()
	if _, _, err := acquireIdentity(dir, u.String(), "other"); err == nil {
		t.Fatal("foreign identity accepted")
	}
	again, lock, err := acquireIdentity(dir, u.String(), "test")
	if err != nil || again != id {
		t.Fatal(again, err)
	}
	defer lock.Close()
	key := filepath.Join(dir, "credential")
	t.Setenv("LOGOS_AGENT_WORKER_KEY_FILE", key)
	old, fresh := strings.Repeat("a", 32), strings.Repeat("b", 32)
	if err := os.WriteFile(key, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := newCoreClient(u, id, func() { t.Error("receipt unexpectedly expired") })
	if err != nil {
		t.Fatal(err)
	}
	denied := make(chan struct{})
	var body []byte
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		if req.Header.Get("X-Logos-Installation") != id.Installation {
			t.Error("wrong installation")
		}
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			return response(200, record{}), nil
		}
		if req.Header.Get("Authorization") == "Bearer "+old {
			body = raw
			close(denied)
			return response(401, nil), nil
		}
		if req.Header.Get("Authorization") != "Bearer "+fresh || !bytes.Equal(body, raw) {
			t.Error("write or credential changed unexpectedly")
		}
		var args record
		if err := json.Unmarshal(raw, &args); err != nil || !uuidPattern.MatchString(stringAt(args, "_request_id")) || args["_issued_at"] == nil {
			t.Error("invalid retry receipt")
		}
		return response(200, true), nil
	})
	ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	finished := make(chan error, 1)
	go func() {
		var ok bool
		finished <- c.store(ctx, "transition_session", record{"session_id": 1}, true, &ok)
	}()
	<-denied
	if err := os.WriteFile(key, []byte(fresh), 0600); err != nil {
		t.Fatal(err)
	}
	if err := c.call(ctx, "heartbeat", record{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
}

func TestArtifactsAreBoundedBeneathTheSessionDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "1")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("report", filepath.Join(dir, "last")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"../report", "alias/report", "last", "."} {
		if _, err := artifact(dir, path, 2); err == nil {
			t.Fatal("accepted", path)
		}
	}
	if _, err := artifact(dir, "report", 1); err == nil {
		t.Fatal("accepted over-limit")
	}
	b, err := artifact(dir, "report", 2)
	if err != nil || string(b) != "{}" {
		t.Fatal(string(b), err)
	}
}

func TestPrivateAdmissionAndScratchMountContract(t *testing.T) {
	base := record{"no_push": true}
	if !supportedJob(base) {
		t.Fatal("manual read-only session rejected")
	}
	for k, v := range (record{"trigger_ref": "issue-5", "trigger_kind": "unknown", "reply_target": "issue-5", "team_repository_id": 1, "repo_url": "https://example.invalid/repo", "repo_slug": "org/repo", "reaction_target": "x"}) {
		row := record{"no_push": true}
		row[k] = v
		if supportedJob(row) {
			t.Fatalf("accepted %v", row)
		}
	}
	root := "/scratch"
	mount := "430 100 8:16 / /scratch rw,relatime - ext4 /dev/x rw"
	if err := verifyMountInfo(mount, root, "8:16"); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{mount + "\n" + mount, strings.Replace(mount, "ext4", "overlay", 1), strings.Replace(mount, ",relatime", ",noexec", 1), mount + "\n431 100 8:16 / /scratch/nested rw - ext4 /dev/x rw", strings.Replace(mount, "8:16", "8:15", 1)} {
		if err := verifyMountInfo(invalid, root, "8:16"); err == nil {
			t.Fatal("accepted mount:", invalid)
		}
	}
	for _, s := range []string{"0", "-1", "1.5", "12345", " 1"} {
		if _, err := scratchLimit(s); err == nil {
			t.Fatal("accepted", s)
		}
	}
	if n, err := scratchLimit("20"); n != 20*gib || err != nil {
		t.Fatal(n, err)
	}
}

func TestPrivateSettlementIgnoresUntrustedPublicationReceipt(t *testing.T) {
	dir := t.TempDir()
	art := filepath.Join(dir, "1")
	if err := os.Mkdir(art, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(art, "result.json"), []byte(`{"pr_url":"https://example.invalid","tokens_in":7,"tokens_out":1,"cost_usd":0.1}`), 0600); err != nil {
		t.Fatal(err)
	}
	row := record{"id": 1, "status": "running", "no_push": true, "memory_mb": 512, "container_id": "agent-1"}
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("k", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse("https://core.invalid/api")
	c := &coreClient{base: u, keyFile: key, contact: make(chan struct{}), http: &http.Client{}}
	var states []string
	c.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var args record
		if err := json.NewDecoder(req.Body).Decode(&args); err != nil {
			t.Fatal(err)
		}
		switch filepath.Base(req.URL.Path) {
		case "get_session":
			return response(200, row), nil
		case "transition_session":
			next := stringAt(args, "target")
			if args["expected_status"] != row["status"] || args["pr_url"] != nil {
				t.Fatal("invalid transition", args)
			}
			if next == "succeeded" && (args["tokens_in"] != float64(7) || args["cost_usd"] != 0.1) {
				t.Fatal("missing usage", args)
			}
			states = append(states, next)
			row["status"] = next
			return response(200, true), nil
		case "add_event":
			return response(200, nil), nil
		default:
			t.Fatal(req.URL.Path)
			return nil, errors.New("unexpected request")
		}
	})
	e := &engine{owner: "owner", http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || !strings.HasSuffix(req.URL.Path, "/containers/json") {
			t.Fatal(req.Method, req.URL)
		}
		return response(200, []any{}), nil
	})}}
	s := newSessionManager(&worker{core: c, engine: e, cfg: config{artifacts: dir}})
	if err := s.recordOutcome(t.Context(), 1, 0, ""); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(states, []string{"finalizing", "succeeded"}) || s.held() != 0 {
		t.Fatal(states, s.held())
	}
}

func TestEgressBrokerOnlyReturnsTheAuthenticatedSessionPolicy(t *testing.T) {
	u, _ := coreURL("https://core.invalid/api")
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte(strings.Repeat("a", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOGOS_AGENT_WORKER_KEY_FILE", key)
	core, err := newCoreClient(u, identity{Core: u.String(), Worker: "fixture", Installation: "fixture"}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	original, rotated := strings.Repeat("a", 64), strings.Repeat("b", 64)
	var status string
	var digest any
	core.http.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		var input struct {
			Session int `json:"session_id"`
		}
		if !strings.HasSuffix(req.URL.Path, "/store/egress_grant") || json.NewDecoder(req.Body).Decode(&input) != nil || input.Session != 7 {
			t.Error("unexpected core lookup")
		}
		if status == "unavailable" {
			return nil, errors.New("synthetic core unavailable")
		}
		return response(200, record{"status": status, "token_hash": digest, "hosts": []string{"packages.example"}, "unrestricted": false}), nil
	})
	w := worker{core: core}
	for _, tc := range []struct {
		request, status string
		storedHash      any
		allowed         bool
	}{
		{"7 " + original + "\n", "running", original, true},
		{"7 " + original + "\n", "unavailable", original, false},
		{"7 " + rotated + "\n", "running", original, false},
		{"7 " + original + "\n", "running", rotated, false},
		{"7 " + rotated + "\n", "running", rotated, true},
		{"7 " + rotated + "\n", "succeeded", rotated, false},
		{"7 " + original + "\n", "finished", original, false},
		{"7 " + rotated + "\n", "running", nil, false},
		{"invalid\n", "running", original, false},
	} {
		status, digest = tc.status, tc.storedHash
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() { w.replyGrant(t.Context(), server); close(done) }()
		client.SetDeadline(time.Now().Add(time.Second))
		if _, err := io.WriteString(client, tc.request); err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(client)
		client.Close()
		<-done
		if err != nil {
			t.Fatal(err)
		}
		var policy record
		if json.Unmarshal(raw, &policy) != nil || (policy != nil) != tc.allowed {
			t.Fatalf("session status %s, hash present %t: got policy %s, want allowed=%t", tc.status, tc.storedHash != nil, raw, tc.allowed)
		}
		if tc.allowed && (len(policy) != 2 || policy["unrestricted"] != false || !reflect.DeepEqual(policy["hosts"], []any{"packages.example"})) {
			t.Fatalf("unexpected disclosure %s", raw)
		}
	}
}
