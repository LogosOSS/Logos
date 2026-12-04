package main

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

var gitCommitSHA = regexp.MustCompile("^[0-9a-f]{40}$")

type release struct {
	ID        int64
	Tag       string
	Published time.Time
}

// A nightly pass queries each repository, ref, and comparison once, including
// failed lookups. Unknown ancestry must never be treated as a proven divergence.
type releaseDiscovery struct {
	github      *gitHubClient
	heads, tags map[[2]string]string
	releases    map[string][]release
	ancestry    map[[3]string]string
}

func newReleaseDiscovery(g *gitHubClient) *releaseDiscovery {
	return &releaseDiscovery{g, make(map[[2]string]string), make(map[[2]string]string), make(map[string][]release), make(map[[3]string]string)}
}

func repositoryAPI(slug string) string {
	if !gitHubRepository.MatchString(slug) {
		return ""
	}
	for part := range strings.SplitSeq(slug, "/") {
		if part == "." || part == ".." {
			return ""
		}
	}
	return "/repos/" + slug
}

type gitRef struct {
	Ref    string
	Object struct{ Type, SHA string }
}

func (d *releaseDiscovery) head(ctx context.Context, slug, branch string) string {
	key := [2]string{slug, branch}
	if sha, found := d.heads[key]; found {
		return sha
	}
	d.heads[key] = ""
	path := repositoryAPI(slug)
	if path == "" || branch == "" || branch == "." || branch == ".." {
		return ""
	}
	var ref gitRef
	if err := d.github.read(ctx, path+"/git/ref/heads/"+url.PathEscape(branch), os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &ref); err == nil && ref.Ref == "refs/heads/"+branch && ref.Object.Type == "commit" && gitCommitSHA.MatchString(ref.Object.SHA) {
		d.heads[key] = ref.Object.SHA
	}
	return d.heads[key]
}

func (d *releaseDiscovery) stable(ctx context.Context, slug string) []release {
	if found, ok := d.releases[slug]; ok {
		return found
	}
	d.releases[slug] = nil
	path := repositoryAPI(slug)
	if path == "" {
		return nil
	}
	var result []release
	for page := 1; page <= 20; page++ {
		var items []struct {
			ID                *int64
			Tag               string  `json:"tag_name"`
			Published         *string `json:"published_at"`
			Draft, Prerelease *bool
		}
		if err := d.github.get(ctx, fmt.Sprintf("%s/releases?per_page=100&page=%d", path, page), os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &items); err != nil || items == nil {
			return nil
		}
		for _, item := range items {
			if item.Draft == nil || *item.Draft || item.Prerelease == nil || *item.Prerelease || item.Published == nil || *item.Published == "" {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, *item.Published)
			if err != nil || item.Tag == "" || item.ID == nil {
				return nil
			}
			result = append(result, release{*item.ID, item.Tag, at})
		}
		if len(items) < 100 {
			slices.SortFunc(result, func(a, b release) int {
				if !a.Published.Equal(b.Published) {
					return b.Published.Compare(a.Published)
				}
				if a.ID > b.ID {
					return -1
				}
				if a.ID < b.ID {
					return 1
				}
				return 0
			})
			d.releases[slug] = result
			return result
		}
	}
	return nil
}

func (d *releaseDiscovery) tagCommit(ctx context.Context, slug, tag string) string {
	key := [2]string{slug, tag}
	if sha, ok := d.tags[key]; ok {
		return sha
	}
	d.tags[key] = ""
	path := repositoryAPI(slug)
	if path == "" || tag == "" || tag == "." || tag == ".." {
		return ""
	}
	endpoint := path + "/git/ref/tags/" + url.PathEscape(tag)
	for range 8 {
		var ref gitRef
		if err := d.github.get(ctx, endpoint, os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &ref); err != nil || !gitCommitSHA.MatchString(ref.Object.SHA) {
			break
		}
		if ref.Object.Type == "commit" {
			d.tags[key] = ref.Object.SHA
			break
		}
		if ref.Object.Type != "tag" {
			break
		}
		endpoint = path + "/git/tags/" + ref.Object.SHA
	}
	return d.tags[key]
}

func (d *releaseDiscovery) compare(ctx context.Context, slug, older, newer string) string {
	if older == newer {
		return "yes"
	}
	key := [3]string{slug, older, newer}
	if result, ok := d.ancestry[key]; ok {
		return result
	}
	path := repositoryAPI(slug)
	answer := "unknown"
	if path != "" && gitCommitSHA.MatchString(older) && gitCommitSHA.MatchString(newer) {
		var comparison struct{ Status string }
		if err := d.github.get(ctx, path+"/compare/"+older+"..."+newer+"?per_page=1", os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &comparison); err == nil {
			switch comparison.Status {
			case "ahead", "identical":
				answer = "yes"
			case "behind", "diverged":
				answer = "no"
			}
		}
	}
	d.ancestry[key] = answer
	return answer
}
