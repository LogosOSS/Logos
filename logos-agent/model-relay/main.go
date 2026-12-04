// The dedicated worker binds one model relay to each isolated session bridge.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const listener = "sandbox-model-listener:80"

var modelPath = regexp.MustCompile(`^[A-Za-z0-9_~-][A-Za-z0-9._~-]*(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*$`)
var sessionGrant = regexp.MustCompile(`^Bearer [A-Za-z0-9_-]{43}$`)

type relay struct {
	mode     string
	endpoint *url.URL
	client   *http.Client
}

func newRelay(mode string) (*relay, error) {
	if mode != "local" && mode != "cloud" {
		return nil, errors.New("model relay mode must be local or cloud")
	}
	endpoint, err := workerEndpoint("model/" + mode + "/v1/")
	if err != nil {
		return nil, err
	}
	return &relay{mode: mode, endpoint: endpoint, client: newCoreClient()}, nil
}

func workerEndpoint(path string) (*url.URL, error) {
	endpoint, err := url.Parse(os.Getenv("LOGOS_AGENT_CORE_URL"))
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return nil, errors.New("LOGOS_AGENT_CORE_URL must be an HTTPS URL for the agent API")
	}
	endpoint.Path = strings.TrimRight(endpoint.Path, "/") + "/worker/v1/" + path
	endpoint.RawPath = ""
	return endpoint, nil
}

func newCoreClient() *http.Client {
	return &http.Client{Transport: &trustTransport{path: os.Getenv("SSL_CERT_FILE")}, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// Each mounted trust bundle owns its connection pool. A replaced or
// invalid bundle cannot lend an already-authenticated connection to a new request.
type trustTransport struct {
	mu      sync.Mutex
	path    string
	info    os.FileInfo
	current *http.Transport
}

func (t *trustTransport) transport() (*http.Transport, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var info os.FileInfo
	var roots *x509.CertPool
	if t.path != "" {
		var err error
		info, err = os.Stat(t.path)
		if err == nil && t.current != nil && os.SameFile(info, t.info) &&
			info.ModTime().Equal(t.info.ModTime()) && info.Size() == t.info.Size() && info.Mode() == t.info.Mode() {
			return t.current, nil
		}
		if t.current != nil {
			t.current.CloseIdleConnections()
			t.current = nil
		}
		if err != nil {
			return nil, err
		}
		certs, err := os.ReadFile(t.path)
		if err != nil {
			return nil, err
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(certs) {
			return nil, errors.New("worker CA bundle contains no certificates")
		}
	} else if t.current != nil {
		return t.current, nil
	}
	t.info = info
	t.current = &http.Transport{
		DialContext:           dialCore,
		TLSClientConfig:       &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 30 * time.Minute,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   64,
		DisableCompression:    true,
	}
	return t.current, nil
}

func (t *trustTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	transport, err := t.transport()
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}
	return transport.RoundTrip(req)
}

func (t *trustTransport) CloseIdleConnections() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.current != nil {
		t.current.CloseIdleConnections()
	}
}

// Limit each blocked Core read or write while allowing a healthy stream to
// run longer than the idle timeout. Each HTTP/1.1 connection serves one stream at a time.
type coreConn struct{ net.Conn }

func (c coreConn) Read(p []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(30 * time.Minute)); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c coreConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(30 * time.Minute)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func dialCore(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return coreConn{conn}, nil
}

func installationID() (string, error) {
	dir := os.Getenv("LOGOS_AGENT_IDENTITY_DIR")
	if dir == "" {
		dir = "/var/lib/logos-agent/identity"
	}
	data, err := os.ReadFile(filepath.Join(dir, ".worker-identity.json"))
	if err != nil {
		return "", err
	}
	var identity struct {
		InstallationID string `json:"installation_id"`
	}
	if err := json.Unmarshal(data, &identity); err != nil {
		return "", err
	}
	raw := strings.Trim(strings.TrimPrefix(identity.InstallationID, "urn:uuid:"), "{}")
	id, err := hex.DecodeString(strings.ReplaceAll(raw, "-", ""))
	if err != nil || len(id) != 16 {
		return "", errors.New("invalid worker installation ID")
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}

func workerHeaders() (http.Header, error) {
	// Both files can be replaced while the relay is running. The runner
	// creates the installation identity only after its relays become healthy.
	data, err := os.ReadFile(os.Getenv("LOGOS_AGENT_WORKER_KEY_FILE"))
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(string(data))
	if len(key) < 32 || strings.IndexFunc(key, func(c rune) bool { return c < ' ' || c > '~' }) >= 0 {
		return nil, errors.New("invalid worker key")
	}
	id, err := installationID()
	if err != nil {
		return nil, err
	}
	environment, worker := os.Getenv("LOGOS_AGENT_ENVIRONMENT"), os.Getenv("LOGOS_AGENT_WORKER_ID")
	if environment == "" || worker == "" {
		return nil, errors.New("missing worker environment or ID")
	}
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+key)
	headers.Set("X-Logos-Environment", environment)
	headers.Set("X-Logos-Worker", worker)
	headers.Set("X-Logos-Installation", id)
	return headers, nil
}

func reject(w http.ResponseWriter, status int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"detail": detail})
}

func (r *relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path == "/v1" || (req.URL.Path != "/healthz" && strings.TrimRight(req.URL.Path, "/") == "/healthz") {
		path := "/healthz"
		if req.URL.Path == "/v1" {
			path = "/v1/"
		}
		target := url.URL{Scheme: "http", Host: req.Host, Path: path, RawQuery: req.URL.RawQuery}
		w.Header().Set("Location", target.String())
		w.WriteHeader(http.StatusTemporaryRedirect)
		return
	}
	if req.URL.Path == "/healthz" {
		if req.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			reject(w, 405, "Method Not Allowed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true}`)
		return
	}
	path, matched := strings.CutPrefix(req.URL.Path, "/v1/")
	if !matched {
		reject(w, 404, "Not Found")
		return
	}
	switch req.Method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
	default:
		w.Header().Set("Allow", "GET, HEAD, POST, PUT, PATCH, DELETE, OPTIONS")
		reject(w, 405, "Method Not Allowed")
		return
	}
	if !modelPath.MatchString(path) || (r.mode == "cloud" && (path != "messages" || req.Method != "POST")) {
		reject(w, 404, "Not Found")
		return
	}
	host, _, err := net.SplitHostPort(req.RemoteAddr)
	if err != nil || net.ParseIP(host) == nil {
		reject(w, 403, "Forbidden")
		return
	}
	headers, err := workerHeaders()
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	headers.Set("X-Logos-Worker-Address", host)
	if r.mode == "cloud" {
		grants := req.Header.Values("Authorization")
		if len(grants) != 1 || !sessionGrant.MatchString(grants[0]) {
			reject(w, 403, "Invalid session model grant")
			return
		}
		headers.Set("X-Logos-Session-Grant", grants[0])
	}
	for _, name := range []string{"Accept", "Content-Type", "Anthropic-Version", "Anthropic-Beta"} {
		if values := req.Header.Values(name); len(values) > 0 {
			headers.Set(name, values[0])
		}
	}
	endpoint := *r.endpoint
	endpoint.Path += path
	endpoint.RawQuery = req.URL.RawQuery
	var body io.Reader
	if req.Method != "GET" && req.Method != "HEAD" {
		body = req.Body
	}
	up, err := http.NewRequestWithContext(req.Context(), req.Method, endpoint.String(), body)
	if err != nil {
		reject(w, 502, "Model gateway unavailable")
		return
	}
	up.Header = headers
	if body != nil {
		up.ContentLength = req.ContentLength
	}
	controller := http.NewResponseController(w)
	controller.EnableFullDuplex()
	res, err := r.client.Do(up)
	if err != nil {
		reject(w, 502, "Model gateway unavailable")
		return
	}
	defer res.Body.Close()
	// Suppress the Go server's content sniffing for a response without a type.
	w.Header()["Content-Type"] = nil
	for _, name := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Retry-After", "Request-Id"} {
		if values := res.Header.Values(name); len(values) > 0 {
			w.Header().Set(name, strings.Join(values, ", "))
		}
	}
	w.WriteHeader(res.StatusCode)
	if err := controller.Flush(); err != nil {
		return
	}
	if _, err := io.Copy(flushingWriter{w, controller}, res.Body); err != nil {
		// Once headers are sent, abort the stream so a partial answer cannot
		// be mistaken for a complete one.
		panic(http.ErrAbortHandler)
	}
}

type flushingWriter struct {
	io.Writer
	controller *http.ResponseController
}

func (w flushingWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}

func run(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: model-relay local|cloud|healthcheck|egress|egress-healthcheck")
	}
	if args[0] == "egress" {
		return serveEgress()
	}
	if args[0] == "egress-healthcheck" {
		conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", egressPort()), 3*time.Second)
		if err != nil {
			return err
		}
		return conn.Close()
	}
	if args[0] == "healthcheck" {
		client := &http.Client{Transport: &http.Transport{}, Timeout: 3 * time.Second}
		response, err := client.Get("http://" + listener + "/healthz")
		if err != nil {
			return err
		}
		defer response.Body.Close()
		if response.StatusCode != 200 {
			return fmt.Errorf("relay health returned %s", response.Status)
		}
		return nil
	}
	handler, err := newRelay(args[0])
	if err != nil {
		return err
	}
	server := http.Server{Addr: listener, Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		stop()
		return server.Shutdown(context.Background())
	}
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
