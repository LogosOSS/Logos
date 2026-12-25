package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"logos.local/agent/prompts"
)

const maxReplyRunes = 60000

var targetPattern = regexp.MustCompile(`^(issue|review_comment):([1-9][0-9]{0,17})(?::([1-9][0-9]{0,17}))?$`)
var answerName = regexp.MustCompile(`^[1-9][0-9]{0,17}\.md$`)

type replyTarget struct{ number, comment int64 }

func parseTarget(raw string) (replyTarget, error) {
	m := targetPattern.FindStringSubmatch(raw)
	if m == nil || (m[1] == "issue") != (m[3] == "") {
		return replyTarget{}, errors.New("invalid GitHub reply target")
	}
	n, _ := strconv.ParseInt(m[2], 10, 64)
	c, _ := strconv.ParseInt(m[3], 10, 64)
	return replyTarget{number: n, comment: c}, nil
}

func pages[T any](ctx context.Context, g gitHub, slug, path string) ([]T, error) {
	var out []T
	for page := 1; page <= 20; page++ {
		var part []T
		err := g.get(ctx, slug, path, url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}, &part)
		if err != nil {
			return nil, err
		}
		if part == nil {
			return nil, errors.New("GitHub listing was not an array")
		}
		out = append(out, part...)
		if len(part) < 100 {
			return out, nil
		}
	}
	return nil, errors.New("GitHub listing exceeded its page limit")
}
func (g gitHub) ourMarker(login, body, marker string) bool {
	if !strings.Contains(body, marker) {
		return false
	}
	if g.verifiedLogin != "" {
		return login == g.verifiedLogin
	}
	return strings.EqualFold(strings.TrimSpace(login), strings.TrimSpace(env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")))
}
func (g gitHub) markerIn(ctx context.Context, slug, path, mark string) (bool, error) {
	rows, err := pages[ghComment](ctx, g, slug, path)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(v ghComment) bool { return g.ourMarker(v.User.Login, v.Body, mark) }), nil
}
func (s *sessionManager) replyFile(id int64, name string) (string, error) {
	limit := int64(envInt("LOGOS_AGENT_ARTIFACT_MAX_BYTES", 1<<20))
	b, err := artifact(filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id)), name, limit)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

func (s *sessionManager) commentAnswers(id int64) (map[int64]string, error) {
	dir := filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id), "replies")
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_DIRECTORY, 0)
	out := map[int64]string{}
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer d.Close()
	names, err := d.Readdirnames(4097)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > 4096 {
		return nil, errors.New("too many reply artifacts")
	}
	total := 0
	for _, name := range names {
		if !answerName.MatchString(name) {
			continue
		}
		body, err := s.replyFile(id, filepath.Join("replies", name))
		if err != nil {
			return nil, err
		}
		if body != "" {
			total += len(body)
			if total > 16<<20 {
				return nil, errors.New("reply artifacts exceed total limit")
			}
			n, _ := strconv.ParseInt(strings.TrimSuffix(name, ".md"), 10, 64)
			out[n] = body
		}
	}
	return out, nil
}
func chunks(body string) []string {
	var parts []string
	r := []rune(body)
	for len(r) > maxReplyRunes {
		cut := maxReplyRunes
		for i := cut - 1; i > 0; i-- {
			if r[i] == '\n' {
				cut = i + 1
				break
			}
		}
		parts = append(parts, string(r[:cut]))
		r = r[cut:]
	}
	if len(r) > 0 {
		parts = append(parts, string(r))
	}
	return parts
}
func truncateAnswer(s string) string {
	if len([]rune(s)) <= maxReplyRunes {
		return s
	}
	return strings.TrimRight(boundedText(s, maxReplyRunes), " \t\r\n") + "\n\n_[answer truncated]_"
}
func (s *sessionManager) noteDelivery(ctx context.Context, id int64, delivered bool) error {
	return s.w.core.store(ctx, "record_reply_attempt", record{"session_id": id, "delivered": delivered}, true, nil)
}
func (s *sessionManager) noAnswer(ctx context.Context, row record) error {
	if stringAt(row, "status") == "succeeded" {
		var note string
		if stringAt(row, "trigger_kind") == "review-request" && !strings.Contains(stringAt(row, "task"), prompts.ReviewOutput()) {
			note = "This review format overrides any request for a summary.\n\n" + prompts.ReviewOutput()
		}
		replaced, err := s.retry(ctx, row, note)
		if err != nil {
			return err
		}
		if !replaced {
			left, err := s.attemptsLeft(ctx, row)
			if err != nil || left {
				return err
			}
		}
	}
	return s.w.core.store(ctx, "abandon_reply", record{"session_id": idAt(row, "id"), "attempts": 5}, true, nil)
}
func (s *sessionManager) deliver(ctx context.Context, id int64) error {
	s.replyMu.Lock()
	defer s.replyMu.Unlock()
	row, err := s.get(ctx, id)
	if err != nil || row == nil || !repositoryFollowup(row) || row["reply_posted_at"] != nil || stringAt(row, "reply_target") == "" {
		return err
	}
	target, err := parseTarget(stringAt(row, "reply_target"))
	if stringAt(row, "trigger_kind") == "review-request" {
		err = s.requestedReview(ctx, row, target)
	} else if err == nil {
		switch stringAt(row, "trigger_kind") {
		case "review":
			err = s.reviewReply(ctx, row, target)
		default:
			err = s.singleReply(ctx, row, target)
		}
	}
	if err != nil && ctx.Err() == nil {
		if recordErr := s.noteDelivery(ctx, id, false); recordErr != nil {
			return errors.Join(err, recordErr)
		}
		return errors.Join(err, s.event(ctx, id, "error", record{"error": "could not post the reply: " + err.Error()}))
	}
	return err
}

func (s *sessionManager) singleReply(ctx context.Context, row record, target replyTarget) error {
	id, slug := idAt(row, "id"), defaultSlug(row)
	text, err := s.replyFile(id, "reply.md")
	if err != nil {
		return err
	}
	var body []string
	if text != "" {
		body = append(body, text)
	}
	answers, err := s.commentAnswers(id)
	if err != nil {
		return err
	}
	for _, n := range slices.Sorted(maps.Keys(answers)) {
		body = append(body, fmt.Sprintf("**Answer to review comment %d:**\n\n%s", n, answers[n]))
	}
	if len(body) == 0 {
		return s.noAnswer(ctx, row)
	}
	var threads map[int64]reviewThread
	if target.comment != 0 {
		threads, err = s.github.reviewThreads(ctx, slug, target.number)
		if err != nil {
			return err
		}
	}
	var posted string
	for index, part := range chunks(strings.Join(body, "\n\n")) {
		mark := fmt.Sprintf("<!-- logos answer %d -->", id)
		if index > 0 {
			mark = fmt.Sprintf("<!-- logos answer %d chunk %d -->", id, index)
		}
		path := fmt.Sprintf("/issues/%d/comments", target.number)
		exists := false
		if target.comment != 0 {
			exists = s.github.threadMarker(threads, target.comment, mark)
			path = fmt.Sprintf("/pulls/%d/comments/%d/replies", target.number, target.comment)
		} else {
			exists, err = s.github.markerIn(ctx, slug, path, mark)
			if err != nil {
				return err
			}
		}
		if exists {
			continue
		}
		var comment ghComment
		content := strings.TrimRight(part, "\r\n \t") + "\n\n" + mark + "\n\n" + disclosure(row)
		if err = s.github.call(ctx, slug, http.MethodPost, path, nil, record{"body": content}, &comment); err != nil {
			return err
		}
		posted = comment.URL
	}
	if err = s.noteDelivery(ctx, id, true); err != nil {
		return err
	}
	return s.event(ctx, id, "pull_request", record{"url": posted, "reply": true})
}
