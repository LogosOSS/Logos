package main

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type assignedPull struct {
	item              gitItem
	branch            string
	unknown, assigned bool
}

func (p *gitPoll) candidates(ctx context.Context, since time.Time, house string) ([]triggerCandidate, error) {
	if p.api == "" {
		return nil, fmt.Errorf("invalid GitHub repository")
	}
	assigned, _, err := p.g.list(ctx, p.api+"/issues", url.Values{"state": {"open"}, "sort": {"updated"}, "direction": {"desc"}, "assignee": {p.login}})
	if err != nil {
		return nil, err
	}
	var out []triggerCandidate
	for _, issue := range assigned {
		if issue.Number <= 0 || issue.Pull != nil {
			continue
		}
		urgency := priorityOf("issue", issue.Labels)
		if urgency.refused || !p.authorizedAssignment(ctx, issue.Number) {
			continue
		}
		n := issue.Number
		fields := taskFields{Number: n, Conversation: p.conversation(ctx, n, false)}
		// An assignment does not authorize later edits by the reporter.
		if p.writer(ctx, issue.User.Login) {
			fields.IncludeReport = true
			fields.Title = strings.TrimSpace(issue.Title)
			fields.Body = fallbackText(limitedText(issue.Body, 6000, "\n\n[issue body truncated]"), "(no description in the issue body)")
		}
		task, err := renderTrigger("issue", fields, p.repo, house)
		if err != nil {
			return nil, err
		}
		out = append(out, triggerCandidate{ref: fmt.Sprintf("issue-%d", n), kind: "issue", title: issue.Title, workspace: queueWorkspaceName("issue", n, issue.Title), task: task, reaction: fmt.Sprintf("%s/issues/%d", p.api, n), reply: fmt.Sprintf("issue:%d", n), urgency: urgency})
	}
	pulls, _, err := p.g.list(ctx, p.api+"/pulls", url.Values{"state": {"open"}, "sort": {"updated"}, "direction": {"desc"}})
	if err != nil {
		return nil, err
	}
	responsible := map[int64]assignedPull{}
	var order []int64
	remember := func(entry gitItem, assigned bool) {
		n := entry.Number
		if _, ok := responsible[n]; ok || n <= 0 {
			return
		}
		live, err := p.pull(ctx, n)
		responsible[n] = assignedPull{entry, p.branch(live), err != nil || live == nil, assigned}
		order = append(order, n)
	}
	for _, entry := range pulls {
		if strings.EqualFold(entry.User.Login, p.login) {
			remember(entry, false)
		}
	}
	for _, entry := range assigned {
		if entry.Pull == nil || entry.Number <= 0 {
			continue
		}
		if _, own := responsible[entry.Number]; !own && p.authorizedAssignment(ctx, entry.Number) {
			remember(entry, true)
		}
	}
	consumed := map[int64]bool{}
	for _, n := range order {
		pr := responsible[n]
		if pr.unknown {
			continue
		}
		path := fmt.Sprintf("%s/pulls/%d", p.api, n)
		reviews, partial, err := p.g.list(ctx, path+"/reviews", nil)
		if err != nil {
			return nil, err
		}
		// Incomplete oldest-first history cannot establish a current change request.
		if partial {
			continue
		}
		review := newestReview(reviews)
		item := pr.item
		entry := triggerCandidate{title: item.Title, branch: pr.branch, workspace: queueWorkspaceName("pr", n, item.Title), reaction: fmt.Sprintf("%s/issues/%d", p.api, n)}
		fields := taskFields{Number: n, Title: item.Title, Branch: pr.branch}
		if review != nil {
			comments, partial, err := p.g.list(ctx, fmt.Sprintf("%s/reviews/%d/comments", path, review.ID), nil)
			if err != nil {
				return nil, err
			}
			if !p.readable(ctx, review.User.Login) {
				for _, c := range comments {
					if !p.mention.MatchString(c.Body) {
						consumed[c.ID] = true
					}
				}
				continue
			}
			if pr.branch == "" || partial {
				continue
			}
			for _, c := range comments {
				consumed[c.ID] = true
			}
			entry.ref = fmt.Sprintf("pr-%d-review-%d", n, review.ID)
			entry.kind = "review"
			entry.urgency = priorityOf("review", item.Labels)
			entry.reply = fmt.Sprintf("issue:%d", n)
			fields.Inline = inlineNotes(comments)
			fields.Reviewer = fallbackText(review.User.Login, "a reviewer")
			fields.Body = fallbackText(limitedText(review.Body, 6000, "\n\n[review body truncated]"), "(no review body; the requested changes are the inline comments below)")
		} else if pr.assigned && pr.branch != "" {
			entry.ref = fmt.Sprintf("pr-%d-assigned", n)
			entry.kind = "takeover"
			entry.urgency = priorityOf("takeover", item.Labels)
			fields.Body = fallbackText(limitedText(item.Body, 6000, "\n\n[description truncated]"), "(no description)")
			fields.Conversation = p.conversation(ctx, n, true)
		} else {
			continue
		}
		entry.task, err = renderTrigger(entry.kind, fields, p.repo, house)
		if err != nil {
			return nil, err
		}
		out = append(out, entry)
	}
	for _, item := range pulls {
		n := item.Number
		if _, own := responsible[n]; own || n <= 0 {
			continue
		}
		actor, team, event, err := p.requester(ctx, item)
		if err != nil {
			return nil, err
		}
		if actor == "" {
			continue
		}
		who := strings.ToLower(actor)
		if team != "" {
			who = "team-" + team
		}
		ref := fmt.Sprintf("pr-%d-review-requested-%s", n, who)
		if event != 0 {
			ref += fmt.Sprintf("-event-%d", event)
		}
		title := fallbackText(item.Title, fmt.Sprintf("#%d", n))
		fields := taskFields{Number: n, Title: title, Body: fallbackText(limitedText(item.Body, 4000, "\n\n[description truncated]"), "(the pull request has no description)"), Requester: actor, Base: fallbackText(p.repo.Base, "main")}
		task, err := renderTrigger("review_request", fields, p.repo, house)
		if err != nil {
			return nil, err
		}
		out = append(out, triggerCandidate{ref: ref, kind: "review-request", title: title, noPush: true, readRef: fmt.Sprintf("refs/pull/%d/head", n), workspace: queueWorkspaceName("pr", n, title), task: task, reaction: fmt.Sprintf("%s/issues/%d", p.api, n), reply: fmt.Sprintf("issue:%d", n), urgency: priorityOf("review", item.Labels)})
	}
	extra, err := p.threads(ctx, since, responsible, consumed, house)
	return append(out, extra...), err
}

type threadKey struct {
	inline bool
	id     int64
}
type commentThread struct {
	number, newest int64
	latest         time.Time
	items          []gitItem
}

func trailingID(s string) int64 {
	s = strings.TrimRight(s, "/")
	i := strings.LastIndexByte(s, '/')
	id, _ := strconv.ParseInt(s[i+1:], 10, 64)
	return id
}
func (p *gitPoll) threads(ctx context.Context, since time.Time, responsible map[int64]assignedPull, consumed map[int64]bool, house string) ([]triggerCandidate, error) {
	groups := map[threadKey]*commentThread{}
	var order []threadKey
	for _, kind := range []string{"issues", "pulls"} {
		items, _, err := p.g.list(ctx, p.api+"/"+kind+"/comments", url.Values{"since": {since.UTC().Format("2006-01-02T15:04:05Z")}, "sort": {"created"}, "direction": {"desc"}})
		if err != nil {
			return nil, err
		}
		for _, c := range items {
			n := trailingID(c.IssueURL)
			key := threadKey{id: n}
			if kind == "pulls" {
				n = trailingID(c.PullURL)
				key = threadKey{true, c.ParentID}
				if key.id == 0 {
					key.id = c.ID
				}
			}
			if n <= 0 || c.ID <= 0 || key.id <= 0 || consumed[c.ID] {
				continue
			}
			_, own := responsible[n]
			login := strings.ToLower(c.User.Login)
			if login == "" || strings.EqualFold(c.User.Login, p.login) {
				continue
			}
			mentioned := p.mention.MatchString(c.Body)
			if slices.Contains(p.bots, login) {
				if !own || !mentioned {
					continue
				}
			} else if strings.HasSuffix(login, "[bot]") || login == "github-actions" || login == "coderabbitai" {
				continue
			}
			if !own && !mentioned {
				continue
			}
			t := groups[key]
			if t == nil {
				t = &commentThread{number: n, newest: c.ID}
				groups[key] = t
				order = append(order, key)
			}
			t.items = append(t.items, c)
			at := c.at()
			if !at.IsZero() && !at.Before(t.latest) || at.IsZero() && t.latest.IsZero() && c.ID > t.newest {
				t.newest = c.ID
				t.latest = at
			}
		}
	}
	var out []triggerCandidate
	for _, key := range order {
		group := groups[key]
		n := group.number
		pr, own := responsible[n]
		item := &pr.item
		branch := pr.branch
		if !own {
			var err error
			item, err = p.pull(ctx, n)
			if err != nil {
				return nil, err
			}
			branch = p.branch(item)
		}
		ref := fmt.Sprintf("thread-%d-issue-%d", n, group.newest)
		reply := fmt.Sprintf("issue:%d", n)
		reaction := fmt.Sprintf("%s/issues/comments/%d", p.api, group.newest)
		if key.inline {
			ref = fmt.Sprintf("thread-%d-inline-%d-%d", n, key.id, group.newest)
			reply = fmt.Sprintf("review_comment:%d:%d", n, key.id)
			reaction = fmt.Sprintf("%s/pulls/comments/%d", p.api, group.newest)
		}
		if own && pr.unknown {
			out = append(out, triggerCandidate{ref: ref, kind: "comment", deferred: true})
			continue
		}
		comments := group.items
		if branch != "" {
			var trusted []gitItem
			for _, c := range comments {
				allowed := false
				if own {
					allowed = p.readable(ctx, c.User.Login)
				} else {
					allowed = p.writer(ctx, c.User.Login)
				}
				if allowed {
					trusted = append(trusted, c)
				}
			}
			if len(trusted) == 0 {
				branch = ""
			} else {
				comments = trusted
			}
		}
		title := fmt.Sprintf("#%d", n)
		if item != nil {
			title = fallbackText(item.Title, title)
		}
		var other []gitItem
		if key.inline && item != nil {
			all, ok := p.inline[n]
			if !ok {
				all, _, _ = p.g.list(ctx, fmt.Sprintf("%s/pulls/%d/comments", p.api, n), nil)
				p.inline[n] = all
			}
			here := map[int64]bool{}
			for _, c := range group.items {
				here[c.ID] = true
			}
			for _, c := range all {
				if c.ID > 0 && !here[c.ID] && (branch == "" || p.readable(ctx, c.User.Login)) {
					other = append(other, c)
				}
			}
		}
		data := threadFields(n, title, comments, other)
		data.Branch = branch
		tpl := "thread_issue"
		c := triggerCandidate{ref: ref, kind: "comment", title: title, branch: branch, noPush: branch == "", reply: reply, reaction: reaction, urgency: priorityOf("comment", pr.item.Labels)}
		if item != nil {
			tpl = "thread_pull"
			c.workspace = queueWorkspaceName("pr", n, title)
			if branch == "" {
				c.readRef = fmt.Sprintf("refs/pull/%d/head", n)
			}
		}
		if branch != "" {
			tpl = "thread_branch"
		}
		var err error
		c.task, err = renderTrigger(tpl, data, p.repo, house)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}
