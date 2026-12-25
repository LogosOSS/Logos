package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

func ordinaryTrigger(row record) bool {
	return slices.Contains([]string{"issue", "comment", "review", "review-request", "takeover"}, stringAt(row, "trigger_kind")) && stringAt(row, "trigger_ref") != ""
}

func repositoryFollowup(row record) bool {
	if !ordinaryTrigger(row) {
		return false
	}
	if row["team_repository_id"] == nil {
		return row["repo_slug"] == nil && row["repo_url"] == nil
	}
	return validLinkedURL(checkoutURL(row), stringAt(row, "repo_slug"))
}

func (s *sessionManager) retry(ctx context.Context, row record, note string) (bool, error) {
	if !repositoryFollowup(row) {
		return false, nil
	}
	var replacement *int64
	err := s.w.core.store(ctx, "retry_session", record{"session_id": idAt(row, "id"), "note": note}, true, &replacement)
	return replacement != nil, err
}

func (s *sessionManager) attemptsLeft(ctx context.Context, row record) (bool, error) {
	ref := stringAt(row, "trigger_ref")
	if !repositoryFollowup(row) {
		return false, nil
	}
	var count int
	err := s.w.core.store(ctx, "attempts_for_trigger", record{"ref": ref}, false, &count)
	return count < 3, err
}
func retryNote(row record) string {
	reason := boundedText(strings.TrimSpace(stringAt(row, "error")), 4000)
	prefix := "Your last attempt at this did not finish"
	if reason != "" {
		prefix += ": " + reason
	} else {
		prefix += "."
	}
	return prefix + " This is the same piece of work, once more."
}

var reactionPath = regexp.MustCompile(`^/(?:issues/(?:comments/)?[1-9][0-9]*|pulls/comments/[1-9][0-9]*)$`)

func (s *sessionManager) react(ctx context.Context, row record, content string) {
	target := stringAt(row, "reaction_target")
	if target == "" || !repositoryFollowup(row) {
		return
	}
	slug := defaultSlug(row)
	path, ok := strings.CutPrefix(target, "/repos/"+slug)
	if !ok || !reactionPath.MatchString(path) {
		return
	}
	if err := s.github.call(ctx, slug, http.MethodPost, path+"/reactions", nil, record{"content": content}, nil); err != nil {
		log.Printf("worker could not leave the %s reaction for session %d", content, idAt(row, "id"))
	}
}
func (s *sessionManager) watchCheck(ctx context.Context, row record) error {
	if !repositoryFollowup(row) {
		return nil
	}
	id := idAt(row, "id")
	finish := func() error {
		return s.w.core.store(ctx, "update_session", record{"session_id": id, "checks_watch": "done"}, true, nil)
	}
	sha, branch := stringAt(row, "checks_sha"), stringAt(row, "branch_name")
	completed, _ := time.Parse(time.RFC3339Nano, stringAt(row, "finished_at"))
	if branch == "" || !commitHash.MatchString(sha) || (!completed.IsZero() && time.Since(completed) > 6*time.Hour) {
		return finish()
	}
	var checks struct {
		Runs []struct {
			Name, Status, Conclusion string
			URL                      string `json:"html_url"`
		} `json:"check_runs"`
		Total int `json:"total_count"`
	}
	if err := s.github.get(ctx, defaultSlug(row), "/commits/"+sha+"/check-runs", url.Values{"per_page": {"100"}}, &checks); err != nil {
		return err
	}
	complete := len(checks.Runs) > 0 && checks.Total <= len(checks.Runs)
	var broken []string
	var firstURL string
	for _, r := range checks.Runs {
		complete = complete && r.Status == "completed"
		if len(broken) < 5 && slices.Contains([]string{"failure", "timed_out", "startup_failure"}, r.Conclusion) {
			if len(broken) == 0 {
				firstURL = r.URL
			}
			broken = append(broken, fmt.Sprintf("%s (%s)", r.Name, r.Conclusion))
		}
	}
	if len(broken) == 0 {
		if complete {
			return finish()
		}
		return nil
	}
	detail := strings.TrimSpace(strings.Join(broken, ", ") + "\n" + firstURL)
	note := fmt.Sprintf("Your last change to `%s` is on the pull request, and its checks did not pass. This is that same piece of work, one round later:\n\n> %s\n\nFix what the checks are complaining about. The linters CI runs are installed in this image, so you can run them on what you changed before you finish.", branch, boundedText(detail, 1500))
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
	return finish()
}

func (s *sessionManager) afterJob(ctx context.Context, row, publication record, success bool) error {
	if !repositoryFollowup(row) {
		return nil
	}
	var err error
	if !success {
		s.react(ctx, row, "confused")
		_, err = s.retry(ctx, row, retryNote(row))
	}
	if sha := stringAt(publication, "pushed_sha"); success && commitHash.MatchString(sha) && stringAt(row, "branch_name") != "" {
		err = errors.Join(err, s.w.core.store(ctx, "update_session", record{"session_id": idAt(row, "id"), "checks_sha": sha, "checks_watch": "pending"}, true, nil))
	}
	if stringAt(row, "reply_target") != "" {
		err = errors.Join(err, s.deliver(ctx, idAt(row, "id")))
	}
	return err
}
