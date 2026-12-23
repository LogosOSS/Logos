package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// All mutable GitHub authority comes from the fixed API origin. Repository,
// login, branch and comment fields received in a response are data.
type gitUser struct{ Login, Slug string }

// Issues and pull requests can carry a label name or a label object.
type gitLabel struct{ Name string }

func (l *gitLabel) UnmarshalJSON(raw []byte) error {
	if len(raw) != 0 && raw[0] == '"' {
		return json.Unmarshal(raw, &l.Name)
	}
	type object gitLabel
	return json.Unmarshal(raw, (*object)(l))
}

type gitItem struct {
	ID, Number, Line                int64
	Title, Body, State, Path, Event string
	User, Actor, Assignee           gitUser
	Labels                          []gitLabel
	RequestedTeams                  []gitUser       `json:"requested_teams"`
	RequestedReviewers              []gitUser       `json:"requested_reviewers"`
	RequestedReviewer               gitUser         `json:"requested_reviewer"`
	RequestedTeam                   gitUser         `json:"requested_team"`
	Pull                            json.RawMessage `json:"pull_request"`
	OriginalLine                    int64           `json:"original_line"`
	ParentID                        int64           `json:"in_reply_to_id"`
	IssueURL                        string          `json:"issue_url"`
	PullURL                         string          `json:"pull_request_url"`
	Created                         string          `json:"created_at"`
	Submitted                       string          `json:"submitted_at"`
	Head                            struct {
		Ref  string
		Repo struct {
			FullName string `json:"full_name"`
		}
	}
}

func (i gitItem) at() time.Time {
	stamp := i.Submitted
	if stamp == "" {
		stamp = i.Created
	}
	t, _ := time.Parse(time.RFC3339Nano, stamp)
	return t
}

func (g *gitHubClient) list(ctx context.Context, path string, params url.Values) ([]gitItem, bool, error) {
	query := url.Values{}
	for k, vals := range params {
		query[k] = slices.Clone(vals)
	}
	var result []gitItem
	query.Set("per_page", "100")
	for page := 1; page <= 20; page++ {
		query.Set("page", strconv.Itoa(page))
		var items []gitItem
		err := g.get(ctx, path+"?"+query.Encode(), os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &items)
		if err != nil {
			return result, true, err
		}
		if items == nil {
			return result, true, nil
		}
		result = append(result, items...)
		if len(items) < 100 {
			return result, false, nil
		}
	}
	return result, true, nil
}

func envMembers(key, fallback string, blankDefault bool) []string {
	raw, exists := os.LookupEnv(key)
	if !exists || blankDefault && strings.TrimSpace(raw) == "" {
		raw = fallback
	}
	var values []string
	for item := range strings.SplitSeq(raw, ",") {
		if name := strings.ToLower(strings.TrimSpace(item)); name != "" {
			values = append(values, name)
		}
	}
	return values
}

type codingRepository struct {
	ID                        *int64
	Slug, Base                string
	URL, Verify, Instructions *string
}

type gitPoll struct {
	g                        *gitHubClient
	repo                     codingRepository
	api, login, token        string
	teams, reviewTeams, bots []string
	protected                map[string]bool
	writers                  map[string]bool
	pulls                    map[int64]*gitItem
	inline                   map[int64][]gitItem
	mention                  *regexp.Regexp
}

func newGitPoll(g *gitHubClient, repo codingRepository) *gitPoll {
	login := setting("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent")
	p := &gitPoll{g: g, repo: repo, api: repositoryAPI(repo.Slug), login: login, token: os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"),
		teams: envMembers("LOGOS_AGENT_TRUSTED_TEAMS", "logos-developers,logos-maintainers", false), reviewTeams: envMembers("LOGOS_AGENT_REVIEW_TEAMS", "logos-maintainers,logos-developers", false), bots: envMembers("LOGOS_AGENT_REVIEW_BOTS", "coderabbitai[bot],Claudia-Anthropica", false), protected: map[string]bool{}, writers: map[string]bool{}, pulls: map[int64]*gitItem{}, inline: map[int64][]gitItem{}, mention: regexp.MustCompile("(?i)@" + regexp.QuoteMeta(login) + `(?:$|[^\pL\pN_])`)}
	for b := range strings.SplitSeq(setting("LOGOS_AGENT_PROTECTED_BRANCHES", "main,develop"), ",") {
		p.protected[strings.TrimSpace(b)] = true
	}
	return p
}

type gitStatus int

func (s gitStatus) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", int(s)) }

func (p *gitPoll) writer(ctx context.Context, login string) bool {
	key := strings.ToLower(login)
	if value, known := p.writers[key]; known {
		return value
	}
	p.writers[key] = false
	if p.api == "" || login == "" || login == ".." || login == "." {
		return false
	}
	org, _, _ := strings.Cut(p.repo.Slug, "/")
	known := false
	for _, team := range p.teams {
		if team == "." || team == ".." {
			continue
		}
		base := "/orgs/" + url.PathEscape(org) + "/teams/" + url.PathEscape(team)
		var membership struct{ State string }
		err := p.g.get(ctx, base+"/memberships/"+url.PathEscape(login), p.token, &membership)
		if err == nil {
			known = true
			if strings.EqualFold(membership.State, "active") {
				p.writers[key] = true
				return true
			}
		} else if errors.Is(err, gitStatus(404)) {
			var visible map[string]any
			if p.g.get(ctx, base, p.token, &visible) == nil {
				known = true
			}
		}
	}
	if known {
		return false
	}
	var result struct{ Permission string }
	if p.g.get(ctx, p.api+"/collaborators/"+url.PathEscape(login)+"/permission", p.token, &result) == nil {
		switch strings.ToLower(result.Permission) {
		case "admin", "maintain", "write":
			p.writers[key] = true
		}
	}
	return p.writers[key]
}

func (p *gitPoll) readable(ctx context.Context, login string) bool {
	return login != "" && (slices.Contains(p.bots, strings.ToLower(login)) || p.writer(ctx, login))
}
func (p *gitPoll) pull(ctx context.Context, n int64) (*gitItem, error) {
	if item, found := p.pulls[n]; found {
		return item, nil
	}
	var item gitItem
	err := p.g.get(ctx, fmt.Sprintf("%s/pulls/%d", p.api, n), p.token, &item)
	if errors.Is(err, gitStatus(404)) {
		p.pulls[n] = nil
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.pulls[n] = &item
	return &item, nil
}
func (p *gitPoll) branch(item *gitItem) string {
	if item == nil {
		return ""
	}
	ref, slug := item.Head.Ref, item.Head.Repo.FullName
	tail := ref[strings.LastIndex(ref, "/")+1:]
	if ref == "" || p.protected[ref] || p.protected[tail] {
		return ""
	}
	if strings.EqualFold(slug, p.repo.Slug) {
		return ref
	}
	owner, _, _ := strings.Cut(slug, "/")
	if p.repo.ID != nil && strings.EqualFold(owner, p.login) && strings.HasPrefix(ref, setting("LOGOS_AGENT_BRANCH_PREFIX", "logos/agent/")) {
		return ref
	}
	return ""
}

func newestReview(items []gitItem) *gitItem {
	positions := map[string]*gitItem{}
	for i := range items {
		v := &items[i]
		switch strings.ToUpper(v.State) {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
		default:
			continue
		}
		if v.ID == 0 || v.User.Login == "" {
			continue
		}
		last := positions[v.User.Login]
		if last == nil || v.at().IsZero() || last.at().IsZero() || !v.at().Before(last.at()) {
			positions[v.User.Login] = v
		}
	}
	var result *gitItem
	for i := range items {
		v := &items[i]
		if positions[v.User.Login] == v && strings.EqualFold(v.State, "CHANGES_REQUESTED") && (result == nil || !v.at().Before(result.at())) {
			result = v
		}
	}
	return result
}

// Only a complete timeline identifies who last assigned the runner.
// A partial response may hide a later assignment or revocation.
func (p *gitPoll) latestAssignment(ctx context.Context, number int64) (gitItem, bool) {
	events, partial, err := p.g.list(ctx, fmt.Sprintf("%s/issues/%d/timeline", p.api, number), nil)
	if err != nil || partial {
		return gitItem{}, false
	}
	for i := len(events) - 1; i >= 0; i-- {
		event := events[i]
		if !strings.EqualFold(event.Assignee.Login, p.login) {
			continue
		}
		switch event.Event {
		case "assigned":
			return event, true
		case "unassigned":
			return gitItem{}, false
		}
	}
	return gitItem{}, false
}

func (p *gitPoll) authorizedAssignment(ctx context.Context, number int64) bool {
	event, ok := p.latestAssignment(ctx, number)
	return ok && p.writer(ctx, event.Actor.Login)
}

func (p *gitPoll) requester(ctx context.Context, pull gitItem) (string, string, int64, error) {
	personal := slices.ContainsFunc(pull.RequestedReviewers, func(u gitUser) bool { return strings.EqualFold(u.Login, p.login) })
	active := map[string]bool{}
	for _, team := range pull.RequestedTeams {
		slug := strings.ToLower(team.Slug)
		if slices.Contains(p.reviewTeams, slug) {
			active[slug] = true
		}
	}
	if !personal && len(active) == 0 {
		return "", "", 0, nil
	}
	events, partial, err := p.g.list(ctx, fmt.Sprintf("%s/issues/%d/timeline", p.api, pull.Number), nil)
	if err != nil || partial {
		return "", "", 0, err
	}
	var actor, team string
	var id int64
	for _, e := range events {
		if e.Event != "review_requested" {
			continue
		}
		slug := strings.ToLower(e.RequestedTeam.Slug)
		if personal && strings.EqualFold(e.RequestedReviewer.Login, p.login) {
			actor, team, id = e.Actor.Login, "", e.ID
		} else if active[slug] {
			actor, team, id = e.Actor.Login, slug, e.ID
		}
	}
	if !p.writer(ctx, actor) {
		return "", "", 0, nil
	}
	return actor, team, id, nil
}

func (p *gitPoll) acknowledge(ctx context.Context, target string) {
	if target == "" || p.api == "" || !strings.HasPrefix(target, p.api+"/") {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.github.com"+target+"/reactions", strings.NewReader(`{"content":"eyes"}`))
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	res, err := p.g.client.Do(req)
	if err == nil {
		res.Body.Close()
	}
}
