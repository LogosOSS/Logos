package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
)

type branchPull struct {
	Number      int
	State, Body string
	Draft       bool
	URL         string `json:"html_url"`
}
type closedPull int

func (n closedPull) Error() string { return fmt.Sprintf("pull request #%d was closed", n) }

// Query the latest PR on this exact head and base, including closed work.
// A fork may have a branch with the same name as an unrelated PR.
func branchPullRequest(dir, slug, branch, base string) (*branchPull, error) {
	owner, _, _ := strings.Cut(cmp.Or(os.Getenv("LOGOS_PUSH_REPO_SLUG"), slug), "/")
	raw, err := command(dir, true, "gh", "api", "--method", "GET", "repos/"+slug+"/pulls", "-f", "head="+owner+":"+branch,
		"-f", "base="+base, "-f", "state=all", "-f", "sort=created", "-f", "direction=desc", "-F", "per_page=1")
	if err != nil {
		return nil, err
	}
	var pulls []branchPull
	if err = json.Unmarshal([]byte(raw), &pulls); err != nil || pulls == nil || len(pulls) > 1 {
		return nil, errors.New("invalid pull request response")
	}
	if len(pulls) == 0 {
		return nil, nil
	}
	pr := &pulls[0]
	if pr.Number <= 0 {
		return nil, errors.New("missing pull request number")
	}
	switch pr.State {
	case "closed":
		return nil, closedPull(pr.Number)
	case "open":
		return pr, nil
	default:
		return nil, errors.New("unknown pull request state")
	}
}

func preparePublication(dir, branch, base string) error {
	slug := strings.TrimSpace(os.Getenv("LOGOS_REPO_SLUG"))
	failed := os.Getenv("LOGOS_SESSION_VERIFICATION") == "failed"
	if slug == "" {
		if failed {
			return errors.New("failed verification requires a repository for the draft pull request")
		}
		return nil
	}
	pr, err := branchPullRequest(dir, slug, branch, base)
	if err != nil || pr == nil || !failed {
		return err
	}
	number := fmt.Sprint(pr.Number)
	if !pr.Draft {
		if _, err = command(dir, true, "gh", "pr", "ready", number, "--repo", slug, "--undo"); err != nil {
			return err
		}
	}
	if body := updateBody(pr.Body); body != pr.Body {
		_, err = command(dir, true, "gh", "pr", "edit", number, "--repo", slug, "--body", body)
	}
	return err
}

func publishPR(dir, branch, base string) (string, error) {
	slug, err := required("LOGOS_REPO_SLUG")
	if err != nil {
		return "", err
	}
	// The PR may have been closed or edited since the pre-push check.
	pr, err := branchPullRequest(dir, slug, branch, base)
	if err != nil {
		return "", err
	}
	reviewerFlag := "--reviewer"
	var args []string
	if pr != nil {
		if pr.URL == "" {
			return "", errors.New("missing pull request URL")
		}
		args = []string{"pr", "edit", fmt.Sprint(pr.Number), "--repo", slug, "--title", subject()}
		if body := updateBody(pr.Body); body != pr.Body {
			args = append(args, "--body", body)
		}
		reviewerFlag = "--add-reviewer"
	} else {
		head := branch
		if s := strings.TrimSpace(os.Getenv("LOGOS_PUSH_REPO_SLUG")); s != "" {
			head = strings.SplitN(s, "/", 2)[0] + ":" + branch
		}
		args = []string{"pr", "create", "--repo", slug, "--base", base, "--head", head, "--title", subject(), "--body", verificationBody()}
		if os.Getenv("LOGOS_SESSION_VERIFICATION") != "passed" {
			args = append(args, "--draft")
		}
	}
	for _, name := range strings.Split(os.Getenv("LOGOS_SESSION_PR_REVIEWERS"), ",") {
		if name = strings.TrimSpace(name); name != "" {
			args = append(args, reviewerFlag, name)
		}
	}
	out, err := command(dir, true, "gh", args...)
	if err != nil {
		return "", err
	}
	if pr != nil {
		return pr.URL, nil
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "https://") {
			return strings.TrimSpace(line), nil
		}
	}
	return "", errors.New("missing pull request URL")
}
