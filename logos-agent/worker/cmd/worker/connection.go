package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

type record map[string]any

func env(k, d string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return d
}
func stringAt(r record, k string) string { v, _ := r[k].(string); return v }
func uuid() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".worker-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	cerr := tmp.Close()
	if err != nil {
		return err
	}
	if cerr != nil {
		return cerr
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

type identity struct {
	Core         string `json:"core_url"`
	Worker       string `json:"worker_id"`
	Installation string `json:"installation_id"`
}

func acquireIdentity(dir, core, worker string) (identity, *os.File, error) {
	if worker == "" {
		return identity{}, nil, errors.New("LOGOS_AGENT_WORKER_ID is required")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return identity{}, nil, err
	}
	lock, err := os.OpenFile(filepath.Join(dir, ".runner.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return identity{}, nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lock.Close()
		return identity{}, nil, errors.New("another runner is using this worker identity")
	}
	var out identity
	path := filepath.Join(dir, ".worker-identity.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		out.Core, out.Worker = core, worker
		out.Installation, err = uuid()
		if err == nil {
			b, err = json.Marshal(out)
		}
		if err == nil {
			err = writeAtomic(path, b, 0644)
		}
	} else if err == nil {
		if err = json.Unmarshal(b, &out); err == nil && (out.Core != core || out.Worker != worker || !uuidPattern.MatchString(out.Installation)) {
			err = errors.New("the identity volume belongs to a different Core or worker")
		}
	}
	if err != nil {
		_ = lock.Close()
		return identity{}, nil, err
	}
	// Engine ownership labels use the same canonical UUID as the relays.
	out.Installation = strings.ToLower(out.Installation)
	return out, lock, nil
}

type httpStatus struct {
	code int
	kind string
}

func (s *httpStatus) Error() string { return fmt.Sprintf("worker API returned HTTP %d", s.code) }

type coreClient struct {
	base                 *url.URL
	identity             identity
	environment, keyFile string
	http                 *http.Client
	mu                   sync.Mutex
	contact              chan struct{}
	expire               context.CancelFunc
}

func coreURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("LOGOS_AGENT_CORE_URL must be an HTTPS URL for the agent API")
	}
	return u, nil
}
func newCoreClient(u *url.URL, id identity, cancel context.CancelFunc) (*coreClient, error) {
	var roots *x509.CertPool
	if path := os.Getenv("SSL_CERT_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		roots = x509.NewCertPool()
		if !roots.AppendCertsFromPEM(data) {
			return nil, errors.New("worker trust bundle contains no certificates")
		}
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.MaxIdleConnsPerHost = 16
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots}
	client := &http.Client{Transport: transport, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &coreClient{base: u, identity: id, environment: os.Getenv("LOGOS_AGENT_ENVIRONMENT"), keyFile: os.Getenv("LOGOS_AGENT_WORKER_KEY_FILE"), http: client, contact: make(chan struct{}), expire: cancel}, nil
}
func (c *coreClient) post(ctx context.Context, path string, query url.Values, body []byte, result any) error {
	u := *c.base
	u.Path = strings.TrimRight(u.Path, "/") + "/worker/v1/" + path
	u.RawPath = ""
	u.RawQuery = query.Encode()
	key, err := os.ReadFile(c.keyFile)
	if err != nil {
		return err
	}
	key = bytes.TrimSpace(key)
	if len(key) < 32 {
		return errors.New("worker key must contain at least 32 printable ASCII characters")
	}
	for _, v := range key {
		if v < 32 || v > 126 {
			return errors.New("invalid worker key")
		}
	}
	req, err := http.NewRequestWithContext(ctx, "POST", u.String(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+string(key))
	req.Header.Set("X-Logos-Environment", c.environment)
	req.Header.Set("X-Logos-Worker", c.identity.Worker)
	req.Header.Set("X-Logos-Installation", c.identity.Installation)
	if query == nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &httpStatus{res.StatusCode, res.Header.Get("X-Logos-Worker-Error")}
	}
	if result != nil {
		decoder := json.NewDecoder(res.Body)
		decoder.UseNumber()
		if err = decoder.Decode(result); err != nil {
			return err
		}
	} else {
		_, err = io.Copy(io.Discard, res.Body)
		if err != nil {
			return err
		}
	}
	if path == "heartbeat" {
		c.mu.Lock()
		close(c.contact)
		c.contact = make(chan struct{})
		c.mu.Unlock()
	}
	return nil
}
func (c *coreClient) call(ctx context.Context, path string, body, result any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.post(ctx, path, nil, b, result)
}
func wait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// A write's receipt ID and issue time cover all retransmissions, including a key rotation.
func (c *coreClient) store(ctx context.Context, op string, arguments record, write bool, result any) error {
	if write {
		copy := record{}
		for k, v := range arguments {
			copy[k] = v
		}
		id, err := uuid()
		if err != nil {
			return err
		}
		copy["_request_id"], copy["_issued_at"] = id, time.Now().Unix()
		arguments = copy
	}
	b, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	for delay := time.Second; ; delay = min(delay*2, 10*time.Second) {
		c.mu.Lock()
		next := c.contact
		c.mu.Unlock()
		err = c.post(ctx, "store/"+op, nil, b, result)
		if err == nil {
			return nil
		}
		var stat *httpStatus
		if errors.As(err, &stat) {
			if stat.code == 401 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-next:
					continue
				}
			}
			if stat.code == 409 && stat.kind == "expired-write" {
				c.expire()
				return err
			}
			if stat.code < 500 && stat.code != 408 && stat.code != 429 {
				return err
			}
		}
		if err = wait(ctx, delay); err != nil {
			return err
		}
	}
}
