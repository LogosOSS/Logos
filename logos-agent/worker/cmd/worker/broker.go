package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

var requestName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}\.json$`)
var githubLogin = regexp.MustCompile(`^(none|\*|[A-Za-z0-9][A-Za-z0-9-]{0,38})$`)
var mention = regexp.MustCompile(`@([A-Za-z0-9])`)

type brokerRequest struct {
	Action   string   `json:"action"`
	Number   *int     `json:"number"`
	Body     *string  `json:"body"`
	Labels   []string `json:"labels"`
	State    string   `json:"state"`
	Assignee *string  `json:"assignee"`
	Page     int      `json:"page"`
}

func parseRequest(b []byte) (brokerRequest, error) {
	r := brokerRequest{State: "open", Page: 1}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return r, err
	}
	if d.Decode(new(any)) != io.EOF || !slices.Contains([]string{"issue", "issues", "comment"}, r.Action) || !slices.Contains([]string{"open", "closed", "all"}, r.State) || r.Page < 1 || r.Page > 50 || len(r.Labels) > 10 {
		return r, errors.New("invalid request arguments")
	}
	if r.Number != nil && (*r.Number < 1 || *r.Number > 1000000000) {
		return r, errors.New("invalid issue number")
	}
	if r.Body != nil && (utf8.RuneCountInString(*r.Body) < 1 || utf8.RuneCountInString(*r.Body) > 20000) {
		return r, errors.New("invalid comment length")
	}
	return r, nil
}
func brokerFiles(art string) ([]string, error) {
	f, err := os.OpenFile(filepath.Join(art, "github-requests"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return !requestName.MatchString(n) })
	slices.Sort(names)
	return names, nil
}
func writeBroker(path string, v record) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err = writeAtomic(path, b, 0600); err != nil {
		return err
	}
	uid := envInt("LOGOS_AGENT_SESSION_UID", 10001)
	// In the container this is a root-only state directory that the session
	// can only mount read-only. Development runners may lack chown.
	_ = os.Chown(path, uid, uid)
	return nil
}
func existing(path string) bool { _, err := os.Lstat(path); return err == nil }
func brokerError(action, msg string) record {
	return record{"ok": false, "action": action, "error": boundedText(msg, 2000)}
}
func (s *sessionManager) brokerPass(ctx context.Context) error {
	rows, err := s.rows(ctx, "running")
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err = s.serveRequests(ctx, r); err != nil {
			return err
		}
	}
	return nil
}
func (s *sessionManager) serveRequests(ctx context.Context, r record) error {
	if !supportedJob(r) || !linked(r) || stringAt(r, "trigger_kind") == "analysis" {
		return nil
	}
	s.brokerMu.Lock()
	defer s.brokerMu.Unlock()
	id := idAt(r, "id")
	var grants record
	if err := s.w.core.store(ctx, "sandbox_permissions", record{"link_id": idAt(r, "team_repository_id"), "repo_slug": stringAt(r, "repo_slug")}, false, &grants); err != nil {
		return err
	}
	mayComment := grants["agent_may_comment"] == true && !(r["no_push"] == true && stringAt(r, "trigger_kind") == "")
	art := filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id))
	names, err := brokerFiles(art)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) || errors.Is(err, syscall.ELOOP) {
		return nil
	}
	if err != nil || len(names) == 0 {
		return err
	}
	dir := filepath.Join(s.w.cfg.state, fmt.Sprint(id), "github")
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	counts := map[string]int{}
	old, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range old {
		if !requestName.MatchString(e.Name()) {
			continue
		}
		if result, err := readDoc(dir, e.Name(), 16<<20); err == nil {
			counts[stringAt(result, "action")]++
		}
	}
	answered := 0
	for _, name := range names {
		out := filepath.Join(dir, name)
		if existing(out) {
			continue
		}
		pending := out + ".pending"
		var result record
		if existing(pending) {
			result = brokerError("unknown", "the runner was interrupted; check before repeating")
		} else {
			b, err := artifact(art, filepath.Join("github-requests", name), 64<<10)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			request, decodeErr := parseRequest(b)
			if err != nil || decodeErr != nil {
				result = brokerError("invalid", "invalid request")
			} else {
				result, err = s.carryRequest(ctx, r, request, pending, counts, mayComment)
				if err != nil && ctx.Err() != nil {
					return ctx.Err()
				}
				if err != nil && result == nil {
					result = brokerError(request.Action, err.Error())
				}
			}
		}
		if err = writeBroker(out, result); err != nil {
			return err
		}
		if err = os.Remove(pending); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		counts[stringAt(result, "action")]++
		answered++
		if answered == 10 {
			break
		}
	}
	return nil
}
func (s *sessionManager) carryRequest(ctx context.Context, row record, r brokerRequest, pending string, counts map[string]int, mayComment bool) (record, error) {
	slug, id := stringAt(row, "repo_slug"), idAt(row, "id")
	event := func(msg string) error { return s.event(ctx, id, "log", record{"lines": []string{"[github] " + msg}}) }
	switch r.Action {
	case "comment":
		if !mayComment {
			return brokerError(r.Action, "comments are not allowed for this repository"), nil
		}
		if r.Number == nil || r.Body == nil {
			return brokerError(r.Action, "a comment needs a number and a body"), nil
		}
		if counts["comment"] >= 30 {
			return brokerError(r.Action, "this session has used all its comments"), nil
		}
		if err := writeBroker(pending, record{"action": r.Action}); err != nil {
			return nil, err
		}
		body := strings.TrimRight(mention.ReplaceAllString(*r.Body, "@\u200b$1"), " \t\r\n") + "\n\n" + disclosure(row)
		var reply ghComment
		if err := s.github.call(ctx, slug, http.MethodPost, fmt.Sprintf("/issues/%d/comments", *r.Number), nil, record{"body": body}, &reply); err != nil {
			return nil, err
		}
		return record{"ok": true, "action": r.Action, "url": reply.URL}, event(fmt.Sprintf("commented on #%d: %s", *r.Number, reply.URL))
	case "issue", "issues":
		if counts["issue"]+counts["issues"] >= 500 {
			return brokerError(r.Action, "this session has used all its reads"), nil
		}
	default:
		return brokerError("invalid", "unknown action"), nil
	}
	if r.Action == "issue" {
		if r.Number == nil {
			return brokerError("issue", "an issue read needs a number"), nil
		}
		issue, err := s.github.issue(ctx, slug, *r.Number)
		if err != nil {
			return nil, err
		}
		return record{"ok": true, "action": "issue", "issue": issue}, event(fmt.Sprintf("read #%d", *r.Number))
	}
	var labels []string
	for _, label := range r.Labels {
		label = strings.TrimSpace(label)
		if label == "" {
			continue
		}
		if utf8.RuneCountInString(label) > 100 || strings.ContainsAny(label, ",\r\n") {
			return brokerError(r.Action, "labels must not contain commas or line breaks"), nil
		}
		labels = append(labels, label)
	}
	query := url.Values{"page": {strconv.Itoa(r.Page)}, "per_page": {"100"}, "state": {r.State}}
	if len(labels) > 0 {
		query.Set("labels", strings.Join(labels, ","))
	}
	if r.Assignee != nil {
		if !githubLogin.MatchString(*r.Assignee) {
			return brokerError(r.Action, "invalid assignee"), nil
		}
		query.Set("assignee", *r.Assignee)
	}
	issues, err := s.github.listIssues(ctx, slug, query)
	if err != nil {
		return nil, err
	}
	return record{"ok": true, "action": r.Action, "issues": issues}, event(fmt.Sprintf("listed issues (labels=%v, state=%s, page=%d)", labels, r.State, r.Page))
}
