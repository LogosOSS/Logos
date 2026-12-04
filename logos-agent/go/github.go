package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// GitHub credentials are sent only to the API's fixed HTTPS origin. A redirect
// or a stored pull-request link cannot select the HTTP destination.
type gitHubClient struct {
	client *http.Client
	login  string
}

func (g *gitHubClient) get(ctx context.Context, path, token string, dest any) error {
	if token == "" {
		return errors.New("GitHub token is not configured")
	}
	return g.read(ctx, path, token, dest)
}

func (g *gitHubClient) read(ctx context.Context, path, token string, dest any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com"+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	response, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
	return json.NewDecoder(response.Body).Decode(dest)
}
func (g *gitHubClient) verify(ctx context.Context) error {
	expected, configured := os.LookupEnv("LOGOS_AGENT_GITHUB_LOGIN")
	if !configured {
		expected = "LogosOSSAgent"
	}
	core := os.Getenv("LOGOS_AGENT_GITHUB_TOKEN")
	session := os.Getenv("LOGOS_AGENT_SESSION_GITHUB_TOKEN")
	if session == "" {
		session = core
	}
	for _, credential := range []struct{ name, token string }{{"LOGOS_AGENT_GITHUB_TOKEN", core}, {"LOGOS_AGENT_SESSION_GITHUB_TOKEN", session}} {
		if credential.token == "" {
			log.Printf("%s is not configured", credential.name)
			continue
		}
		var account struct {
			Login string `json:"login"`
		}
		if err := g.get(ctx, "/user", credential.token, &account); err != nil || account.Login == "" {
			log.Printf("%s could not be verified", credential.name)
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(account.Login), strings.TrimSpace(expected)) {
			return fmt.Errorf("%s authenticates as %q, configured agent account is %q", credential.name, account.Login, expected)
		}
		g.login = account.Login
		log.Printf("%s verified for GitHub account %q", credential.name, account.Login)
	}
	return nil
}

var gitHubRepository = regexp.MustCompile(`^[a-zA-Z0-9._-]+/[a-zA-Z0-9._-]+$`)

func (g *gitHubClient) pull(ctx context.Context, link string) map[string]any {
	start := strings.LastIndex(link, "/pull/")
	if start < 0 {
		return nil
	}
	raw, _, _ := strings.Cut(link[start+len("/pull/"):], "/")
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return nil
	}
	repo := setting("LOGOS_AGENT_REPO_SLUG", "LogosOSS/Logos")
	if !gitHubRepository.MatchString(repo) {
		return nil
	}
	for _, part := range strings.Split(repo, "/") {
		if part == "." || part == ".." {
			return nil
		}
	}
	var result map[string]any
	if err := g.get(ctx, "/repos/"+repo+"/pulls/"+strconv.FormatInt(n, 10), os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &result); err != nil || result == nil {
		return nil
	}
	summary := make(map[string]any)
	for _, key := range []string{"number", "state", "draft", "merged", "title", "additions", "deletions", "changed_files"} {
		summary[key] = result[key]
	}
	return summary
}
