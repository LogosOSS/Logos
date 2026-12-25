package main

import (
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
	"unicode"
	"unicode/utf8"
)

type inlineNote struct {
	Path string `json:"path"`
	Line int64  `json:"line"`
	Body string `json:"body"`
}

const findingLimit = 500

func reviewFindings(raw []byte) ([]inlineNote, bool) {
	var notes []inlineNote
	if json.Unmarshal(raw, &notes) != nil || notes == nil {
		return nil, false
	}
	for i := range notes {
		n := &notes[i]
		n.Body, n.Path = strings.TrimSpace(n.Body), strings.TrimSpace(n.Path)
		if n.Path == "" || n.Line <= 0 || n.Body == "" || utf8.RuneCountInString(n.Body) > findingLimit {
			return nil, false
		}
	}
	return notes, true
}

func (s *sessionManager) findings(id int64) ([]inlineNote, bool, error) {
	limit := int64(envInt("LOGOS_AGENT_ARTIFACT_MAX_BYTES", 1<<20))
	raw, err := artifact(filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id)), "review-comments.json", limit)
	if errors.Is(err, os.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	notes, valid := reviewFindings(raw)
	return notes, valid, nil
}

func (s *sessionManager) submitVerdict(ctx context.Context, row record, path, sha, mark string, notes []inlineNote, posted *ghComment) error {
	footer := "\n\n" + disclosure(row)
	suffix := "\n\n" + mark + footer
	review := record{"commit_id": sha, "event": "APPROVE", "body": "Accepted" + suffix}
	var reasons []string
	if len(notes) > 0 {
		review["event"] = "REQUEST_CHANGES"
		review["body"] = "Rejected" + suffix
		comments := make([]record, 0, len(notes))
		for _, n := range notes {
			comments = append(comments, record{"path": n.Path, "line": n.Line, "side": "RIGHT", "body": n.Body + footer})
			reasons = append(reasons, fmt.Sprintf("- `%s:%d` %s", n.Path, n.Line, n.Body))
		}
		review["comments"] = comments
	}
	post := func() error { return s.github.call(ctx, defaultSlug(row), http.MethodPost, path, nil, review, posted) }
	err := post()
	if !errors.Is(err, gitHubError(422)) || len(notes) == 0 {
		return err
	}
	// GitHub may reject an inline anchor. Preserve the verdict and the reviewed commit.
	summary := strings.Join(reasons, "\n")
	if runes := []rune(summary); len(runes) > findingLimit {
		summary = strings.TrimRightFunc(string(runes[:findingLimit-1]), unicode.IsSpace) + "…"
	}
	delete(review, "comments")
	review["body"] = "Rejected\n\n" + summary + suffix
	return post()
}

func (s *sessionManager) requestedReview(ctx context.Context, row record, target replyTarget) error {
	id, slug := idAt(row, "id"), defaultSlug(row)
	abandon := func() error {
		return s.w.core.store(ctx, "abandon_reply", record{"session_id": id, "attempts": 5}, true, nil)
	}
	if target.number <= 0 || target.comment != 0 || stringAt(row, "status") != "succeeded" {
		return abandon()
	}
	answer, err := s.replyFile(id, "reply.md")
	if err != nil {
		return err
	}
	notes, valid, err := s.findings(id)
	if err != nil {
		return err
	}
	verdict := "Accepted"
	if len(notes) > 0 {
		verdict = "Rejected"
	}
	saved, err := artifact(filepath.Join(s.w.cfg.state, fmt.Sprint(id)), "reviewed-sha", 256)
	sha := strings.TrimSpace(string(saved))
	if !valid || !strings.EqualFold(answer, verdict) || err != nil || !commitHash.MatchString(sha) {
		return s.noAnswer(ctx, row)
	}
	mark := fmt.Sprintf("<!-- logos answer %d -->", id)
	path := fmt.Sprintf("/pulls/%d", target.number)
	exists, err := s.github.markerIn(ctx, slug, path+"/reviews", mark)
	if err != nil {
		return err
	}
	var posted ghComment
	if !exists {
		var pull struct {
			State string
			Head  struct{ SHA string }
		}
		if err = s.github.get(ctx, slug, path, nil, &pull); err != nil {
			return err
		}
		if pull.State != "open" {
			return abandon()
		}
		if pull.Head.SHA != sha {
			return s.noAnswer(ctx, row)
		}
		if err = s.submitVerdict(ctx, row, path+"/reviews", sha, mark, notes, &posted); err != nil {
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

func (s reviewState) save(path string) error {
	// Runners resuming a partial delivery iterate both lists, even before
	// the first reply or thread resolution.
	if s.Replied == nil {
		s.Replied = []int64{}
	}
	if s.Resolved == nil {
		s.Resolved = []string{}
	}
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
		return s.singleReply(ctx, row, target)
	}
	var review struct{ User ghUser }
	path := fmt.Sprintf("/pulls/%d/reviews/%s", target.number, match[2])
	err := s.github.get(ctx, slug, path, nil, &review)
	if errors.Is(err, gitHubError(404)) {
		return s.singleReply(ctx, row, target)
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
