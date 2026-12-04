package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

type sessionRef struct {
	PR     string
	Owner  string
	Status string
}

func (d database) session(ctx context.Context, id int64) (sessionRef, error) {
	var s sessionRef
	err := d.QueryRowContext(ctx, "SELECT coalesce(worker_id,''),status,coalesce(pr_url,'') FROM agent_sessions WHERE id=$1", id).Scan(&s.Owner, &s.Status, &s.PR)
	return s, err
}

func (d database) workerReady(ctx context.Context, owner string) (bool, error) {
	var ready bool
	err := d.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM agent_worker_registry WHERE worker_id=$1 AND ready AND last_contact > now() - interval '30 seconds')", owner).Scan(&ready)
	return ready, err
}

type event struct {
	ID        int64           `json:"id"`
	SessionID int64           `json:"session_id"`
	Time      time.Time       `json:"ts"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload"`
}

func (d database) events(ctx context.Context, id, after, limit int64) ([]event, error) {
	rows, err := d.QueryContext(ctx, "SELECT id,session_id,ts,kind,payload FROM agent_events WHERE session_id=$1 AND id>$2 ORDER BY id LIMIT $3", id, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []event{}
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.ID, &e.SessionID, &e.Time, &e.Kind, &e.Payload); err != nil {
			return nil, err
		}
		result = append(result, e)
	}
	return result, rows.Err()
}

var errUnsafeArtifact = errors.New("artifact cannot be safely read")

// Pin each directory and match its inode to the non-symlink entry. A rename
// between look-up and open must never redirect an operator to another session.
func readArtifact(id int64, directories []string, name string, limit int64) ([]byte, error) {
	return readArtifactAt(setting("LOGOS_AGENT_ARTIFACT_ROOT", "/var/lib/logos-agent/artifacts"), id, directories, name, limit)
}

func readArtifactAt(directory string, id int64, directories []string, name string, limit int64) ([]byte, error) {
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, part := range append([]string{strconv.FormatInt(id, 10)}, directories...) {
		info, err := root.Lstat(part)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errUnsafeArtifact
		}
		next, err := root.OpenRoot(part)
		if err != nil {
			return nil, err
		}
		defer next.Close()
		pinned, err := next.Stat(".")
		if err != nil || !os.SameFile(info, pinned) {
			return nil, errUnsafeArtifact
		}
		root = next
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") {
		return nil, errUnsafeArtifact
	}
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errUnsafeArtifact
	}
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	pinned, err := file.Stat()
	if err != nil || !os.SameFile(info, pinned) || pinned.Size() > limit {
		return nil, errUnsafeArtifact
	}
	data, err := io.ReadAll(io.LimitReader(file, limit))
	if err != nil {
		return nil, err
	}
	last, err := file.Stat()
	if err != nil || last.Size() > limit {
		return nil, errUnsafeArtifact
	}
	return data, nil
}

type message struct {
	ID        string `json:"id"`
	Actor     string `json:"actor"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}
type sessionMessages struct {
	Messages []message `json:"messages"`
	Omitted  int64     `json:"omitted"`
}

var messageID = regexp.MustCompile("^[a-f0-9]{32}$")
var messageActor = regexp.MustCompile("^(main|child-[a-f0-9]{8})$")

func parseMessages(data []byte) (sessionMessages, bool) {
	// Pydantic's strict object schema defaults omitted fields, rejects explicit
	// null, and strips extra keys from the view returned to the browser.
	var raw map[string]json.RawMessage
	if !utf8.Valid(data) || json.Unmarshal(data, &raw) != nil || raw == nil {
		return sessionMessages{}, false
	}
	m := sessionMessages{Messages: []message{}}
	if json.Unmarshal(data, &m) != nil || m.Messages == nil || len(m.Messages) > 64 || m.Omitted < 0 || string(raw["omitted"]) == "null" {
		return m, false
	}
	var entries []map[string]json.RawMessage
	if v, ok := raw["messages"]; ok && json.Unmarshal(v, &entries) != nil {
		return m, false
	}
	for i, entry := range m.Messages {
		if !messageID.MatchString(entry.ID) || !messageActor.MatchString(entry.Actor) || entry.Text == "" || utf8.RuneCountInString(entry.Text) > 16384 || string(entries[i]["truncated"]) == "null" {
			return m, false
		}
	}
	return m, true
}

func (a *agentAPI) sessionArtifact(w http.ResponseWriter, r *http.Request, id int64, owner, op, name string) {
	var data []byte
	var err error
	status := 200
	if owner != "" {
		ready, e := a.store.workerReady(r.Context(), owner)
		if e != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		if !ready {
			reject(w, 503, "The assigned agent worker is unavailable")
			return
		}
		args := map[string]any{"session_id": id}
		if op == "screenshot" {
			args["name"] = name
		}
		answer, e := a.commands.call(r.Context(), owner, op, args)
		if e != nil {
			reject(w, 503, e.Error())
			return
		}
		data, status = answer.data, answer.status
	} else {
		var directories []string
		if op == "screenshot" {
			directories = []string{"screenshots"}
		}
		data, err = readArtifact(id, directories, name, commandLimit(op))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || op == "screenshot" {
				status = 404
			} else {
				status = 503
			}
		}
	}
	if op == "messages" && status == 404 {
		respond(w, 200, sessionMessages{Messages: []message{}})
		return
	}
	if status != 200 {
		detail := "Worker data unavailable"
		if owner == "" {
			if op == "screenshot" {
				detail = "Screenshot not found"
			} else {
				detail = "Session messages could not be read"
			}
		}
		reject(w, status, detail)
		return
	}
	if op == "messages" {
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
		if r.Header.Get("If-None-Match") != etag {
			m, ok := parseMessages(data)
			if !ok {
				reject(w, 503, "Session messages could not be read")
				return
			}
			messageHeaders(w, etag)
			respond(w, 200, m)
			return
		}
		messageHeaders(w, etag)
		w.WriteHeader(304)
		return
	}
	kind := mime.TypeByExtension(filepath.Ext(name))
	if kind == "" {
		kind = "application/octet-stream"
	}
	w.Header().Set("Content-Type", kind)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Write(data)
}
func messageHeaders(w http.ResponseWriter, etag string) {
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Vary", "Authorization")
}

func boundedQuery(r *http.Request, key string, fallback, min, max int64) (int64, bool) {
	values, exists := r.URL.Query()[key]
	if !exists {
		return fallback, true
	}
	value, err := strconv.ParseInt(values[len(values)-1], 10, 64)
	return value, err == nil && value >= min && (max < 0 || value <= max)
}

func (a *agentAPI) sessions(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/sessions/"), "/")
	detail := len(parts) == 1 && parts[0] != ""
	pull := len(parts) == 2 && parts[1] == "pull-request"
	retry := len(parts) == 2 && parts[1] == "retry"
	queue := len(parts) == 2 && parts[1] == "queue"
	cancel := len(parts) == 2 && parts[1] == "cancel"
	screenshot := len(parts) == 3 && parts[1] == "screenshots" && parts[2] != ""
	list := len(parts) == 2 && parts[1] == "events"
	stream := len(parts) == 2 && parts[1] == "stream"
	messages := len(parts) == 2 && parts[1] == "messages"
	if (!detail && !pull && !cancel && !retry && !queue && !screenshot && !list && !messages && !stream) || parts[0] == "" {
		reject(w, 404, "Not Found")
		return
	}
	method := http.MethodGet
	if cancel || queue || retry {
		method = http.MethodPost
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		reject(w, 405, "Method Not Allowed")
		return
	}
	principal, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		reject(w, 422, "Invalid session ID")
		return
	}
	if retry {
		a.retrySession(w, r, id, principal.name)
		return
	}
	if queue {
		a.moveSession(w, r, id, principal.name)
		return
	}
	if detail {
		a.sessionList(w, r, &id)
		return
	}
	if screenshot && (strings.Contains(parts[2], "\\") || strings.HasPrefix(parts[2], ".")) {
		reject(w, 400, "Invalid name")
		return
	}
	after, validAfter := boundedQuery(r, "after_id", 0, 0, -1)
	limit, validLimit := boundedQuery(r, "limit", 500, 1, 2000)
	if (list || stream) && !validAfter || list && !validLimit {
		reject(w, 422, "Invalid event query")
		return
	}
	s, err := a.store.session(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, 404, "Session not found")
		return
	}
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	switch {
	case pull:
		respond(w, 200, map[string]any{"pull_request": a.github.pull(r.Context(), s.PR)})
	case cancel:
		a.cancelSession(w, r, id, s)
	case screenshot:
		a.sessionArtifact(w, r, id, s.Owner, "screenshot", parts[2])
	case messages:
		a.sessionArtifact(w, r, id, s.Owner, "messages", "messages.json")
	case stream:
		a.stream(w, r.Context(), id, after)
	case list:
		events, err := a.store.events(r.Context(), id, after, limit)
		if err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
		respond(w, 200, events)
	}
}
