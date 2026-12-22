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
	"regexp"
	"strconv"
	"strings"
	"time"
)

var slugPattern = regexp.MustCompile(`^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$`)

func validSlug(slug string) bool {
	if !slugPattern.MatchString(slug) {
		return false
	}
	for part := range strings.SplitSeq(slug, "/") {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}
func validLinkedURL(raw, slug string) bool {
	if !validSlug(slug) {
		return false
	}
	if strings.HasPrefix(raw, "git@github.com:") {
		return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(raw, "git@github.com:"), ".git"), slug)
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	isSSH := u.Scheme == "ssh" || u.Scheme == "git+ssh" || u.Scheme == "ssh+git"
	if u.Scheme != "https" && !isSSH {
		return false
	}
	if u.User != nil && (!isSSH || u.User.String() != "git") {
		return false
	}
	return strings.EqualFold(strings.TrimSuffix(strings.TrimPrefix(u.Path, "/"), ".git"), slug)
}

func linked(row record) bool {
	return row["team_repository_id"] != nil && validSlug(stringAt(row, "repo_slug"))
}

// Analysis and fleet checkouts use their repository link to read the
// authorized source. It must not also grant the sandbox a broker or proxy.
func usesRepositorySandbox(row record) bool {
	return linked(row) && stringAt(row, "trigger_kind") != "analysis" && !advisoryJob(row)
}

func defaultSlug(row record) string {
	if slug := stringAt(row, "repo_slug"); slug != "" {
		return slug
	}
	return env("LOGOS_AGENT_REPO_SLUG", "LogosOSS/Logos")
}
func checkoutURL(row record) string {
	if path := stringAt(row, "repo_url"); path != "" {
		return path
	}
	return env("LOGOS_AGENT_REPO_URL", "https://github.com/LogosOSS/Logos.git")
}

type gitHubError int

func (e gitHubError) Error() string { return fmt.Sprintf("GitHub returned HTTP %d", int(e)) }

type gitHub struct {
	client        *http.Client
	verifiedLogin string
}

func newGitHub() gitHub {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return gitHub{client: &http.Client{Transport: tr, Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}
func (g gitHub) call(ctx context.Context, slug, method, endpoint string, query url.Values, body, dest any) error {
	if !validSlug(slug) || strings.ContainsAny(endpoint, "?#") || strings.Contains(endpoint, "..") {
		return errors.New("invalid GitHub repository operation")
	}
	return g.api(ctx, method, "/repos/"+slug+endpoint, query, body, dest)
}
func (g gitHub) api(ctx context.Context, method, path string, query url.Values, body, dest any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	var input io.Reader
	if body != nil {
		input = bytes.NewReader(encoded)
	}
	u := url.URL{Scheme: "https", Host: "api.github.com", Path: path, RawQuery: query.Encode()}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), input)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if token := os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return gitHubError(res.StatusCode)
	}
	if dest == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	d := json.NewDecoder(io.LimitReader(res.Body, 16<<20))
	d.UseNumber()
	return d.Decode(dest)
}
func (g gitHub) get(ctx context.Context, slug, path string, q url.Values, dest any) error {
	return g.call(ctx, slug, http.MethodGet, path, q, nil, dest)
}
func (g gitHub) pushTarget(ctx context.Context, slug, login string) (string, error) {
	var upstream struct {
		FullName    string `json:"full_name"`
		Permissions struct{ Push bool }
	}
	if err := g.get(ctx, slug, "", nil, &upstream); err != nil {
		return "", err
	}
	if upstream.FullName == "" {
		upstream.FullName = slug
	}
	if !strings.EqualFold(upstream.FullName, slug) {
		return "", errors.New("GitHub returned another repository")
	}
	if upstream.Permissions.Push {
		return "", nil
	}
	_, name, _ := strings.Cut(slug, "/")
	target := login + "/" + name
	var fork struct {
		Fork     bool
		FullName string `json:"full_name"`
		Parent   struct {
			FullName string `json:"full_name"`
		}
	}
	err := g.get(ctx, target, "", nil, &fork)
	if errors.Is(err, gitHubError(404)) {
		var created struct {
			FullName string `json:"full_name"`
		}
		if err = g.call(ctx, slug, http.MethodPost, "/forks", nil, record{"default_branch_only": true}, &created); err != nil {
			return "", err
		}
		if !strings.EqualFold(created.FullName, target) {
			return "", errors.New("GitHub fork did not belong to configured account")
		}
		ready, stop := context.WithTimeout(ctx, 2*time.Minute)
		defer stop()
		for {
			err = g.get(ready, target, "", nil, &fork)
			if !errors.Is(err, gitHubError(404)) {
				break
			}
			if err = wait(ready, 3*time.Second); err != nil {
				return "", err
			}
		}
	}
	if err != nil {
		return "", err
	}
	if !fork.Fork || !strings.EqualFold(fork.FullName, target) || !strings.EqualFold(fork.Parent.FullName, slug) {
		return "", errors.New("refusing a repository that is not the expected fork")
	}
	return fork.FullName, nil
}

type ghUser struct{ Login string }
type ghLabel struct{ Name string }
type ghIssue struct {
	Number, Comments   int
	Title, State, Body string
	User               ghUser
	Labels             []ghLabel
	Assignees          []ghUser
	Pull               json.RawMessage `json:"pull_request"`
	Updated            string          `json:"updated_at"`
}

func (i ghIssue) view() record {
	labels := make([]string, 0, len(i.Labels))
	for _, it := range i.Labels {
		labels = append(labels, it.Name)
	}
	owners := make([]string, 0, len(i.Assignees))
	for _, it := range i.Assignees {
		owners = append(owners, it.Login)
	}
	return record{"number": i.Number, "title": i.Title, "state": i.State, "is_pull_request": i.Pull != nil, "labels": labels, "assignees": owners}
}
func boundedText(s string, limit int) string { r := []rune(s); return string(r[:min(len(r), limit)]) }

type ghComment struct {
	ID      int64
	Body    string
	User    ghUser
	Created string `json:"created_at"`
	URL     string `json:"html_url"`
}

func (g gitHub) issue(ctx context.Context, slug string, n int) (record, error) {
	path := "/issues/" + strconv.Itoa(n)
	var issue ghIssue
	if err := g.get(ctx, slug, path, nil, &issue); err != nil {
		return nil, err
	}
	var comments []record
	total := 0
	incomplete := true
	for page := 1; page <= 20; page++ {
		var chunk []ghComment
		if err := g.get(ctx, slug, path+"/comments", url.Values{"page": {strconv.Itoa(page)}, "per_page": {"100"}}, &chunk); err != nil {
			return nil, err
		}
		if chunk == nil {
			break
		}
		total += len(chunk)
		for _, c := range chunk {
			comments = append(comments, record{"author": c.User.Login, "created_at": c.Created, "body": boundedText(c.Body, 20000)})
		}
		if len(comments) > 100 {
			comments = comments[len(comments)-100:]
		}
		if len(chunk) < 100 {
			incomplete = false
			break
		}
	}
	out := issue.view()
	out["author"] = issue.User.Login
	out["body"] = boundedText(issue.Body, 20000)
	if comments == nil {
		comments = []record{}
	}
	out["comments"], out["comments_incomplete"] = comments, incomplete || total > 100
	return out, nil
}
func (g gitHub) listIssues(ctx context.Context, slug string, q url.Values) ([]record, error) {
	var rows []ghIssue
	if err := g.get(ctx, slug, "/issues", q, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("GitHub issue listing was not an array")
	}
	out := make([]record, 0, len(rows))
	for _, item := range rows {
		v := item.view()
		v["comments"], v["updated_at"] = item.Comments, item.Updated
		out = append(out, v)
	}
	return out, nil
}
func disclosure(row record) string {
	model := strings.Map(func(c rune) rune {
		if strings.ContainsRune("`<>\r\n", c) {
			return -1
		}
		return c
	}, strings.TrimSpace(stringAt(row, "model")))
	if model == "" {
		model = "unknown model"
	}
	return fmt.Sprintf("<sub>🤖 Written by %s with the model `%s` · Logos agent session %d</sub>", env("LOGOS_AGENT_GITHUB_LOGIN", "LogosOSSAgent"), boundedText(model, 200), idAt(row, "id"))
}
