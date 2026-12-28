package main

import (
	"context"
	"embed"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/template"

	"logos.local/agent/prompts"
)

//go:embed prompts/triggers/*.txt
var taskFiles embed.FS
var triggerTemplates = template.Must(template.ParseFS(taskFiles, "prompts/triggers/*.txt"))

type taskFields struct {
	IncludeReport                                                                bool
	Number                                                                       int64
	Title, Body, Branch, Base, Requester, Reviewer, Conversation, Inline, Others string
}

func (taskFields) ReviewOutput() string { return prompts.ReviewOutput() }

func limitedText(s string, limit int, suffix string) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > limit {
		return string(r[:limit]) + suffix
	}
	return string(r)
}
func fallbackText(s, otherwise string) string {
	if s == "" {
		return otherwise
	}
	return s
}
func renderTrigger(name string, data taskFields, repo codingRepository, house string) (string, error) {
	var out strings.Builder
	if err := triggerTemplates.ExecuteTemplate(&out, name+".txt", data); err != nil {
		return "", err
	}
	body := strings.TrimSpace(out.String())
	if repo.ID != nil {
		return (manualRepository{Slug: &repo.Slug, Branch: &repo.Base, Verify: repo.Verify, Instructions: repo.Instructions}).task(body), nil
	}
	if rules := strings.TrimSpace(house); rules != "" {
		body += "\n\n" + rules
	}
	return body, nil
}
func (g gitItem) line() string {
	if g.Line != 0 {
		return strconv.FormatInt(g.Line, 10)
	}
	if g.OriginalLine != 0 {
		return strconv.FormatInt(g.OriginalLine, 10)
	}
	return "?"
}
func (g gitItem) where() string {
	if g.Path == "" {
		return ""
	}
	return " on " + g.Path + ":" + g.line()
}
func (g gitItem) wrote() string {
	return fallbackText(g.User.Login, "somebody") + g.where() + " wrote:\n" + limitedText(g.Body, 3000, " […]")
}
func inlineNotes(items []gitItem) string {
	var parts []string
	for _, c := range items {
		body := limitedText(c.Body, 3000, " […]")
		if body == "" {
			continue
		}
		s := "- "
		if c.ID != 0 {
			s += fmt.Sprintf("[comment %d] ", c.ID)
		}
		parts = append(parts, s+fallbackText(c.Path, "?")+":"+c.line()+"\n  "+body)
	}
	if len(parts) == 0 {
		return ""
	}
	return "Inline comments:\n\n" + strings.Join(parts, "\n\n") + "\n\n"
}
func (p *gitPoll) conversation(ctx context.Context, n int64, isPR bool) string {
	var entries []gitItem
	var missing []string
	sources := []struct{ name, route string }{{"comments", fmt.Sprintf("%s/issues/%d/comments", p.api, n)}}
	if isPR {
		sources = append([]struct{ name, route string }{{"reviews", fmt.Sprintf("%s/pulls/%d/reviews", p.api, n)}, {"inline comments", fmt.Sprintf("%s/pulls/%d/comments", p.api, n)}}, sources...)
	}
	for _, source := range sources {
		items, partial, err := p.g.list(ctx, source.route, nil)
		if err != nil {
			name := source.name
			if !isPR {
				name = "the issue's comments"
			}
			missing = append(missing, name)
			continue
		}
		if partial {
			missing = append(missing, fmt.Sprintf("%s beyond the first %d", source.name, len(items)))
		}
		for _, c := range items {
			c.State = strings.ToLower(strings.ReplaceAll(c.State, "_", " "))
			c.Body = strings.TrimSpace(c.Body)
			if c.Body == "" && c.State != "changes requested" && c.State != "approved" {
				continue
			}
			entries = append(entries, c)
		}
	}
	slices.SortStableFunc(entries, func(a, b gitItem) int { return a.at().Compare(b.at()) })
	var parts []string
	outsiders := 0
	for _, c := range entries {
		if !p.readable(ctx, c.User.Login) {
			outsiders++
			continue
		}
		state := ""
		if c.State != "" {
			state = " (" + c.State + ")"
		}
		body := fallbackText(c.Body, "(no text — "+fallbackText(c.State, "no verdict")+")")
		parts = append(parts, c.User.Login+c.where()+state+" wrote:\n"+limitedText(body, 3000, " […]"))
	}
	if outsiders != 0 {
		missing = append(missing, fmt.Sprintf("%d comment(s) from accounts the runner does not take direction from", outsiders))
	}
	if len(parts) > 40 {
		missing = append(missing, fmt.Sprintf("%d older comment(s), beyond what fits in a task", len(parts)-40))
		parts = parts[len(parts)-40:]
	}
	gap := ""
	if len(missing) > 0 {
		gap = "Some of the conversation could not be read (" + strings.Join(missing, ", ") + "); what follows is incomplete. Treat a point you cannot see as unresolved rather than as absent, and say so in your final message.\n\n"
	}
	if len(parts) == 0 {
		return fallbackText(gap, "Nothing has been said on it yet.\n\n")
	}
	return gap + "The conversation so far, oldest first:\n\n" + strings.Join(parts, "\n\n---\n\n") + "\n\n"
}

func threadFields(number int64, title string, comments, other []gitItem) taskFields {
	data := taskFields{Number: number, Title: title}
	var parts []string
	for _, c := range comments[:min(len(comments), 20)] {
		parts = append(parts, c.wrote())
	}
	data.Conversation = strings.Join(parts, "\n\n---\n\n")
	parts = parts[:0]
	for _, c := range other[max(0, len(other)-20):] {
		if strings.TrimSpace(c.Body) != "" {
			parts = append(parts, c.wrote())
		}
	}
	if len(parts) > 0 {
		data.Others = "The comment you are answering refers to review comments on this pull request that are not in your own thread. They are here so you can act on what was asked rather than say you cannot see them:\n\n" + strings.Join(parts, "\n\n---\n\n")
		if len(other) > 20 {
			data.Others += "\n\n[more review comments on this pull request were not included]"
		}
		data.Others += "\n\n"
	}
	return data
}
