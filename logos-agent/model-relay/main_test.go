package main

import (
	"bufio"
	"context"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	testKey = "a-worker-key-at-least-32-characters-long"
	testID  = "aff07cd6-8779-455e-a743-9e83da09befe"
)

func writeFixture(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
}

func startRelay(t *testing.T, mode string, core http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(core)
	t.Cleanup(server.Close)
	dir := t.TempDir()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	writeFixture(t, filepath.Join(dir, "ca.pem"), string(cert))
	writeFixture(t, filepath.Join(dir, "key"), testKey+"\n")
	writeFixture(t, filepath.Join(dir, ".worker-identity.json"), fmt.Sprintf(`{"installation_id":%q}`, testID))
	t.Setenv("SSL_CERT_FILE", filepath.Join(dir, "ca.pem"))
	t.Setenv("LOGOS_AGENT_CORE_URL", server.URL+"/api/agent/")
	t.Setenv("LOGOS_AGENT_WORKER_KEY_FILE", filepath.Join(dir, "key"))
	t.Setenv("LOGOS_AGENT_IDENTITY_DIR", dir)
	t.Setenv("LOGOS_AGENT_ENVIRONMENT", "dev")
	t.Setenv("LOGOS_AGENT_WORKER_ID", "worker-a")
	r, err := newRelay(mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.client.CloseIdleConnections)
	session := httptest.NewServer(r)
	t.Cleanup(session.Close)
	return session
}

func TestModelRelayAcrossTLS(t *testing.T) {
	for _, mode := range []string{"local", "cloud"} {
		t.Run(mode, func(t *testing.T) {
			grant := "Bearer " + strings.Repeat("x", 43)
			const body = `{"stream":true}`
			session := startRelay(t, mode, func(w http.ResponseWriter, req *http.Request) {
				want := "/api/agent/worker/v1/model/" + mode + "/v1/messages?param=1&param=2"
				if req.URL.RequestURI() != want || req.Method != "POST" {
					t.Errorf("unexpected upstream route %s %s", req.Method, req.URL)
				}
				wantHeaders := map[string]string{
					"Authorization": "Bearer " + testKey, "X-Logos-Worker-Address": "127.0.0.1",
					"X-Logos-Worker": "worker-a", "X-Logos-Environment": "dev", "X-Logos-Installation": testID,
					"Content-Type": "application/json", "Anthropic-Version": "a", "Anthropic-Beta": "b", "Accept": "text/event-stream",
					"X-Logos-Session-Grant": "", "X-Api-Key": "", "X-Forwarded-For": "",
				}
				if mode == "cloud" {
					wantHeaders["X-Logos-Session-Grant"] = grant
				}
				for name, value := range wantHeaders {
					if req.Header.Get(name) != value {
						t.Errorf("wrong upstream %s header", name)
					}
				}
				got, err := io.ReadAll(req.Body)
				if err != nil || string(got) != body {
					t.Errorf("unexpected request body %q, err %v", got, err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Authorization", "private")
				w.Header().Set("Request-Id", "abc")
				w.WriteHeader(202)
				fmt.Fprint(w, "data: done\n\n")
			})
			req, err := http.NewRequest("POST", session.URL+"/v1/messages?param=1&param=2", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{
				"Authorization": grant, "X-Logos-Session-Grant": "untrusted", "X-Logos-Worker-Address": "untrusted",
				"X-Forwarded-For": "untrusted", "X-Api-Key": "private", "Anthropic-Version": "a", "Anthropic-Beta": "b",
				"Content-Type": "application/json", "Accept": "text/event-stream",
			} {
				req.Header.Set(name, value)
			}
			res, err := session.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			got, err := io.ReadAll(res.Body)
			if err != nil || res.StatusCode != 202 || string(got) != "data: done\n\n" ||
				res.Header.Get("Authorization") != "" || res.Header.Get("Request-Id") != "abc" ||
				res.Header.Get("Content-Type") != "text/event-stream" {
				t.Fatalf("unexpected response %s %q headers %v, err %v", res.Status, got, res.Header, err)
			}
		})
	}
}

func TestHealthBeforeEnrollmentAndKeyRotation(t *testing.T) {
	keys := make(chan string, 2)
	session := startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
		keys <- req.Header.Get("Authorization")
		w.WriteHeader(204)
	})
	keyFile := filepath.Join(t.TempDir(), "key")
	t.Setenv("LOGOS_AGENT_WORKER_KEY_FILE", keyFile)
	for _, tc := range []struct {
		path   string
		key    string
		status int
	}{
		{"/healthz", "", 200},
		{"/v1/models", "", 500},
		{"/v1/models", testKey, 204},
		{"/v1/models", testKey + "-rotated", 204},
	} {
		if tc.key != "" {
			writeFixture(t, keyFile, tc.key)
		}
		res, err := session.Client().Get(session.URL + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Fatalf("%s: got %d, want %d", tc.path, res.StatusCode, tc.status)
		}
		if tc.key != "" && <-keys != "Bearer "+tc.key {
			t.Fatal("relay used the wrong key after rotation")
		}
	}
}

func TestCloudSurface(t *testing.T) {
	session := startRelay(t, "cloud", func(w http.ResponseWriter, req *http.Request) {
		t.Errorf("out-of-scope request reached Core")
	})
	valid := "Bearer " + strings.Repeat("_", 43)
	for _, tc := range []struct {
		method, path string
		grants       []string
		status       int
	}{
		{"GET", "/v1/models", nil, 404}, {"GET", "/v1/messages", nil, 404},
		{"POST", "/v1/../messages", []string{valid}, 404}, {"POST", "/worker/v1/store/get_session", nil, 404},
		{"GET", "/worker/v1/store/get_session", nil, 404}, {"GET", "/internal/agent_credentials", nil, 404},
		{"POST", "/v1/messages", nil, 403}, {"POST", "/v1/messages", []string{"Bearer short"}, 403},
		{"POST", "/v1/messages", []string{valid, valid}, 403},
	} {
		req, err := http.NewRequest(tc.method, session.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, grant := range tc.grants {
			req.Header.Add("Authorization", grant)
		}
		res, err := session.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != tc.status {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, res.StatusCode, tc.status)
		}
	}
}

func TestCoreRedirectIsReturned(t *testing.T) {
	session := startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/api/agent/worker/v1/model/local/v1/models" {
			t.Errorf("relay followed redirect to %s", req.URL.Path)
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(307)
	})
	res, err := session.Client().Get(session.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 307 || res.Header.Get("Location") != "" {
		t.Fatalf("unexpected redirect %s %v", res.Status, res.Header)
	}
}

func TestClientDisconnectReleasesCore(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("after_headers_%t", streaming), func(t *testing.T) {
			started, ended := make(chan struct{}), make(chan struct{})
			stop := make(chan struct{})
			session := startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
				io.Copy(io.Discard, req.Body)
				if streaming {
					io.WriteString(w, "data: first\n\n")
					w.(http.Flusher).Flush()
				}
				close(started)
				select {
				case <-req.Context().Done():
					close(ended)
				case <-stop:
				}
			})
			defer close(stop)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", session.URL+"/v1/messages", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			result := make(chan error, 1)
			go func() {
				res, err := session.Client().Do(req)
				if res != nil {
					defer res.Body.Close()
					if streaming && err == nil {
						line, readErr := bufio.NewReader(res.Body).ReadString('\n')
						if readErr != nil || line != "data: first\n" {
							err = fmt.Errorf("first event %q: %v", line, readErr)
						}
					}
				}
				result <- err
			}()
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("Core did not receive request")
			}
			if streaming {
				if err := <-result; err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			select {
			case <-ended:
			case <-time.After(2 * time.Second):
				t.Fatal("disconnect did not cancel the pending Core request")
			}
			if !streaming {
				<-result
			}
		})
	}
}

func TestRejectInvalidCoreConfiguration(t *testing.T) {
	t.Setenv("SSL_CERT_FILE", "")
	for _, target := range []string{"http://core", "https://user@core", "https://core/a?q=v", "https://core/#frag"} {
		t.Setenv("LOGOS_AGENT_CORE_URL", target)
		if _, err := newRelay("local"); err == nil {
			t.Errorf("accepted invalid Core URL %s", target)
		}
	}
}

func TestTrustBundleRotationClosesPool(t *testing.T) {
	session := startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(204)
	})
	bundle := os.Getenv("SSL_CERT_FILE")
	trusted, err := os.ReadFile(bundle)
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		newBundle string
		status    int
	}{{"", 204}, {"not a certificate", 502}, {string(trusted), 204}} {
		if step.newBundle != "" {
			replacement := bundle + ".new"
			writeFixture(t, replacement, step.newBundle)
			if err := os.Rename(replacement, bundle); err != nil {
				t.Fatal(err)
			}
		}
		res, err := session.Client().Get(session.URL + "/v1/models")
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != step.status {
			t.Fatalf("got %d after trust bundle change, want %d", res.StatusCode, step.status)
		}
	}
}

func TestTrailingSlashRedirects(t *testing.T) {
	session := startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
		t.Error("redirect reached Core")
	})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for path, location := range map[string]string{"/healthz/?test=1": "/healthz?test=1", "/v1": "/v1/"} {
		req, err := http.NewRequest(http.MethodGet, session.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "other.invalid"
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 307 || res.Header.Get("Location") != location {
			t.Errorf("unexpected redirect from %s: %s %s", path, res.Status, res.Header.Get("Location"))
		}
	}
}
