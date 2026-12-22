package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var workerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}$`)
var modelPath = regexp.MustCompile(`^[A-Za-z0-9_~-][A-Za-z0-9._~-]*(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*$`)
var sessionGrant = regexp.MustCompile(`^Bearer [A-Za-z0-9_-]{43}$`)
var modelMethods = map[string]bool{"GET": true, "HEAD": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "OPTIONS": true}

type identity struct{ name, environment, installation string }

func credential(r *http.Request) (identity, error) {
	name, env := r.Header.Get("X-Logos-Worker"), r.Header.Get("X-Logos-Environment")
	scheme, key, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	unauth := errors.New("Invalid agent worker credential")
	if (env != "dev" && env != "test" && env != "prod") || env != os.Getenv("LOGOS_AGENT_ENVIRONMENT") ||
		!workerName.MatchString(name) || !strings.EqualFold(scheme, "Bearer") || len(key) < 32 || len(key) > 1024 {
		return identity{}, unauth
	}
	data, err := os.ReadFile(os.Getenv("LOGOS_AGENT_WORKER_KEYS_FILE"))
	var keys map[string]json.RawMessage
	var digest string
	if err != nil || json.Unmarshal(data, &keys) != nil || json.Unmarshal(keys[name], &digest) != nil {
		return identity{}, unauth
	}
	hash := sha256.Sum256([]byte(key))
	if subtle.ConstantTimeCompare([]byte(digest), []byte(hex.EncodeToString(hash[:]))) != 1 {
		return identity{}, unauth
	}
	installation, ok := canonicalUUID(r.Header.Get("X-Logos-Installation"))
	if !ok {
		return identity{}, errors.New("Invalid worker installation")
	}
	return identity{name, env, installation}, nil
}

func canonicalUUID(value string) (string, bool) {
	raw := strings.Trim(strings.TrimPrefix(value, "urn:uuid:"), "{}")
	id, err := hex.DecodeString(strings.ReplaceAll(raw, "-", ""))
	if err != nil || len(id) != 16 {
		return "", false
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), true
}

// Text IDs may have leading zeroes and separators between digits. Never
// round them through float64: a neighbouring row can belong to another job.
var decimalID = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*$`)

func parseDecimalID(text string) (int64, bool) {
	if !decimalID.MatchString(text) {
		return 0, false
	}
	id, err := strconv.ParseInt(strings.ReplaceAll(text, "_", ""), 10, 64)
	return id, err == nil
}

func grantSessionID(value any) (int64, bool) {
	switch id := value.(type) {
	case string:
		return parseDecimalID(strings.TrimSpace(id))
	case json.Number:
		// JSON numeric values may use a decimal point or exponent. Keep
		// integer literals in range even when a floating conversion would round.
		if strings.ContainsAny(string(id), ".eE") {
			return intArg(id)
		}
		n, err := id.Int64()
		return n, err == nil
	default:
		return 0, false
	}
}

// HTTPX applies the 30-minute timeout to individual reads/writes. The Unix
// gateway may send tokens for longer than that while continuously making progress.
type gatewayConn struct{ net.Conn }

func (c gatewayConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(30 * time.Minute))
	return c.Conn.Read(p)
}
func (c gatewayConn) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(30 * time.Minute))
	return c.Conn.Write(p)
}

func (a *agentAPI) model(w http.ResponseWriter, r *http.Request, worker, mode, path string) {
	transport := a.models[mode]
	if transport == nil {
		respond(w, 422, map[string]any{"detail": []any{map[string]any{"type": "literal_error", "loc": []string{"path", "mode"}, "msg": "Input should be 'local' or 'cloud'", "input": mode, "ctx": map[string]string{"expected": "'local' or 'cloud'"}}}})
		return
	}
	if !modelPath.MatchString(path) || (mode == "cloud" && (path != "messages" || r.Method != http.MethodPost)) {
		reject(w, 404, "Not Found")
		return
	}
	secret := os.Getenv("LOGOS_INTERNAL_SECRET")
	if secret == "" {
		reject(w, 503, "Core model gateway is not configured")
		return
	}
	tag, err := peerTag(worker, r.Header.Get("X-Logos-Worker-Address"))
	if err != nil {
		reject(w, 400, "Invalid session address")
		return
	}
	target := url.URL{Scheme: "http", Host: "localhost", Path: "/v1/" + path, RawQuery: r.URL.RawQuery}
	var body io.Reader
	if r.Method != "GET" && r.Method != "HEAD" {
		body = r.Body
	}
	up, err := http.NewRequestWithContext(r.Context(), r.Method, target.String(), body)
	if err != nil {
		reject(w, 502, "Model gateway unavailable")
		return
	}
	if body != nil {
		up.ContentLength = r.ContentLength
	}
	up.Header.Set("X-Logos-Worker-Address", tag)
	up.Header.Set("X-Logos-Worker-Proof", "Bearer "+secret)
	if mode == "cloud" {
		values := r.Header.Values("X-Logos-Session-Grant")
		if len(values) != 1 || !sessionGrant.MatchString(values[0]) {
			reject(w, 403, "Invalid session model grant")
			return
		}
		up.Header.Set("Authorization", values[0])
	}
	for _, key := range []string{"Accept", "Content-Type", "Anthropic-Version", "Anthropic-Beta"} {
		if vs := r.Header.Values(key); len(vs) > 0 {
			up.Header.Set(key, vs[0])
		}
	}
	controller := http.NewResponseController(w)
	controller.EnableFullDuplex()
	response, err := transport.RoundTrip(up)
	if err != nil {
		reject(w, 502, "Model gateway unavailable")
		return
	}
	defer response.Body.Close()
	w.Header()["Content-Type"] = nil
	for _, key := range []string{"Content-Type", "Content-Encoding", "Cache-Control", "Retry-After", "Request-Id"} {
		if vs := response.Header.Values(key); len(vs) > 0 {
			w.Header().Set(key, strings.Join(vs, ", "))
		}
	}
	w.WriteHeader(response.StatusCode)
	if err := controller.Flush(); err != nil {
		return
	}
	if _, err := io.Copy(flushWriter{w, controller}, response.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

type flushWriter struct {
	io.Writer
	controller *http.ResponseController
}

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if err == nil {
		err = w.controller.Flush()
	}
	return n, err
}
