package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

type inlineNote struct {
	Path string `json:"path"`
	Line int64  `json:"line"`
	Body string `json:"body"`
}

func (s *sessionManager) inlineNotes(id int64) ([]inlineNote, string, error) {
	raw, err := s.replyFile(id, "review-comments.json")
	if err != nil || raw == "" {
		return nil, "", err
	}
	var items []any
	d := json.NewDecoder(strings.NewReader(raw))
	d.UseNumber()
	if d.Decode(&items) != nil || items == nil {
		return nil, "\n\n```\n" + raw + "\n```", nil
	}
	var accepted []inlineNote
	var extra strings.Builder
	for _, item := range items {
		obj, ok := item.(map[string]any)
		if !ok {
			b, _ := json.Marshal(item)
			fmt.Fprintf(&extra, "\n\n%s", b)
			continue
		}
		body := strings.TrimSpace(stringAt(obj, "body"))
		if body == "" {
			continue
		}
		path := strings.TrimSpace(stringAt(obj, "path"))
		number, ok := obj["line"].(json.Number)
		line, _ := number.Int64()
		if ok && line > 0 && path != "" {
			accepted = append(accepted, inlineNote{Path: path, Line: line, Body: body})
			continue
		}
		if path != "" {
			fmt.Fprintf(&extra, "\n\n**`%s`**\n\n%s", path, body)
		} else {
			fmt.Fprintf(&extra, "\n\n%s", body)
		}
	}
	return accepted, extra.String(), nil
}
func (s *sessionManager) requestedReview(ctx context.Context, row record, target replyTarget) error {
	id, slug := idAt(row, "id"), defaultSlug(row)
	notes, extra, err := s.inlineNotes(id)
	if err != nil {
		return err
	}
	plain := func() error {
		var body strings.Builder
		for _, c := range notes {
			fmt.Fprintf(&body, "\n\n**`%s:%d`**\n\n%s", c.Path, c.Line, c.Body)
		}
		body.WriteString(extra)
		return s.singleReply(ctx, row, target, body.String())
	}
	if len(notes) == 0 || target.comment != 0 {
		return plain()
	}
	saved, err := artifact(filepath.Join(s.w.cfg.state, fmt.Sprint(id)), "reviewed-sha", 256)
	sha := string(bytes.TrimSpace(saved))
	if err != nil || !commitHash.MatchString(sha) {
		return plain()
	}
	body, err := s.replyFile(id, "reply.md")
	if err != nil {
		return err
	}
	mark := fmt.Sprintf("<!-- logos answer %d -->", id)
	var parts []string
	for _, x := range []string{body, strings.TrimSpace(extra), mark} {
		if x != "" {
			parts = append(parts, x)
		}
	}
	body = strings.Join(parts, "\n\n")
	if len([]rune(body)) > maxReplyRunes {
		return plain()
	}
	path := fmt.Sprintf("/pulls/%d/reviews", target.number)
	exists, err := s.github.markerIn(ctx, slug, path, mark)
	if err != nil {
		return err
	}
	var posted ghComment
	if !exists {
		var comments []record
		for _, c := range notes {
			comments = append(comments, record{"path": c.Path, "line": c.Line, "side": "RIGHT", "body": c.Body + "\n\n" + disclosure(row)})
		}
		err = s.github.call(ctx, slug, http.MethodPost, path, nil, record{"commit_id": sha, "event": "COMMENT", "body": body + "\n\n" + disclosure(row), "comments": comments}, &posted)
		if errors.Is(err, gitHubError(422)) {
			return plain()
		}
		if err != nil {
			return err
		}
	}
	if err = s.noteDelivery(ctx, id, true); err != nil {
		return err
	}
	return s.event(ctx, id, "pull_request", record{"url": posted.URL, "reply": true})
}

type reviewState struct {
	Replied   []int64  `json:"replied"`
	Resolved  []string `json:"resolved_threads"`
	Summary   bool     `json:"summary_posted"`
	Requested bool     `json:"review_rerequested"`
}

func (s *reviewState) save(path string) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	return writeAtomic(path, data, 0644)
}

var reviewReference = regexp.MustCompile(`^pr-([1-9][0-9]*)-review-([1-9][0-9]*)$`)

func localReference(row record) string {
	ref := stringAt(row, "trigger_ref")
	return ref[strings.LastIndex(ref, ":")+1:]
}
func (s *sessionManager) reviewReply(ctx context.Context, row record, target replyTarget) error {
	id, slug := idAt(row, "id"), defaultSlug(row)
	match := reviewReference.FindStringSubmatch(localReference(row))
	if target.comment != 0 || len(match) != 3 || match[1] != strconv.FormatInt(target.number, 10) {
		return s.singleReply(ctx, row, target, "")
	}
	var review struct{ User ghUser }
	path := fmt.Sprintf("/pulls/%d/reviews/%s", target.number, match[2])
	err := s.github.get(ctx, slug, path, nil, &review)
	if errors.Is(err, gitHubError(404)) {
		return s.singleReply(ctx, row, target, "")
	}
	if err != nil {
		return err
	}
	comments, err := pages[ghComment](ctx, s.github, slug, path+"/comments")
	if err != nil {
		return err
	}
	dir := filepath.Join(s.w.cfg.state, fmt.Sprint(id))
	statePath := filepath.Join(dir, "review_reply_state.json")
	var state reviewState
	if raw, err := artifact(dir, "review_reply_state.json", 1<<20); err == nil {
		_ = json.Unmarshal(raw, &state)
	}
	perComment, err := s.commentAnswers(id)
	if err != nil {
		return err
	}
	summary, err := s.replyFile(id, "reply.md")
	if err != nil {
		return err
	}
	wanted := map[int64]bool{}
	for _, c := range comments {
		if c.ID <= 0 {
			continue
		}
		wanted[c.ID] = true
		if strings.TrimSpace(c.Body) != "" && perComment[c.ID] == "" && !slices.Contains(state.Replied, c.ID) {
			return s.noAnswer(ctx, row)
		}
	}
	for n := range perComment {
		if !wanted[n] || slices.Contains(state.Replied, n) {
			delete(perComment, n)
		}
	}
	if len(perComment) == 0 && summary == "" && !state.Summary && len(state.Replied) == 0 {
		return s.noAnswer(ctx, row)
	}
	var threads map[int64]reviewThread
	if len(perComment)+len(state.Replied) > 0 {
		threads, err = s.github.reviewThreads(ctx, slug, target.number)
		if err != nil {
			return err
		}
	}
	for _, n := range slices.Sorted(maps.Keys(perComment)) {
		mark := fmt.Sprintf("<!-- logos reply %d %d -->", id, n)
		var posted ghComment
		if !s.github.threadMarker(threads, n, mark) {
			path := fmt.Sprintf("/pulls/%d/comments/%d/replies", target.number, n)
			body := truncateAnswer(perComment[n]) + "\n\n" + mark + "\n\n" + disclosure(row)
			if err = s.github.call(ctx, slug, http.MethodPost, path, nil, record{"body": body}, &posted); err != nil {
				return err
			}
		}
		state.Replied = append(state.Replied, n)
		if err = state.save(statePath); err != nil {
			return err
		}
		if posted.URL != "" {
			if err = s.event(ctx, id, "pull_request", record{"url": posted.URL, "reply": true, "comment": n}); err != nil {
				return err
			}
		}
	}
	for _, n := range state.Replied {
		t := threads[n]
		if t.ID == "" || slices.Contains(state.Resolved, t.ID) {
			continue
		}
		if !t.Resolved {
			var reply record
			err = s.github.graph(ctx, resolveQuery, record{"id": t.ID}, &reply)
			var graph graphError
			permanent := errors.As(err, &graph) && slices.Contains([]string{"NOT_FOUND", "FORBIDDEN", "UNAUTHENTICATED"}, string(graph))
			if err != nil && !permanent {
				return err
			}
		}
		state.Resolved = append(state.Resolved, t.ID)
		if err = state.save(statePath); err != nil {
			return err
		}
	}
	if summary != "" && !state.Summary {
		mark := fmt.Sprintf("<!-- logos summary %d -->", id)
		path := fmt.Sprintf("/issues/%d/comments", target.number)
		exists, err := s.github.markerIn(ctx, slug, path, mark)
		if err != nil {
			return err
		}
		var posted ghComment
		if !exists {
			body := truncateAnswer(summary) + "\n\n" + mark + "\n\n" + disclosure(row)
			if err = s.github.call(ctx, slug, http.MethodPost, path, nil, record{"body": body}, &posted); err != nil {
				return err
			}
		}
		state.Summary = true
		if err = state.save(statePath); err != nil {
			return err
		}
		if posted.URL != "" {
			if err = s.event(ctx, id, "pull_request", record{"url": posted.URL, "reply": true}); err != nil {
				return err
			}
		}
	}
	if !state.Requested && review.User.Login != "" && stringAt(row, "status") == "succeeded" {
		path := fmt.Sprintf("/pulls/%d/requested_reviewers", target.number)
		if err = s.github.call(ctx, slug, http.MethodPost, path, nil, record{"reviewers": []string{review.User.Login}}, nil); err != nil {
			return err
		}
		state.Requested = true
		if err = state.save(statePath); err != nil {
			return err
		}
		if err = s.event(ctx, id, "pull_request", record{"review_rerequested": review.User.Login}); err != nil {
			return err
		}
	}
	return s.noteDelivery(ctx, id, true)
}
