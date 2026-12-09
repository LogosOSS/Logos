package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

const threadQuery = `query ReviewThreads($owner: String!, $name: String!, $number: Int!, $after: String) {
  repository(owner:$owner, name:$name) {
    pullRequest(number:$number) {
      reviewThreads(first:100, after:$after) {
        nodes { id isResolved comments(first:100) {
          nodes { databaseId body author { login } }
          pageInfo { hasNextPage endCursor }
        } }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}`
const threadCommentsQuery = `query ThreadComments($id: ID!, $after: String) {
  node(id:$id) { ... on PullRequestReviewThread {
    comments(first:100, after:$after) {
      nodes { databaseId body author { login } }
      pageInfo { hasNextPage endCursor }
    }
  } }
}`
const resolveQuery = `mutation ResolveReviewThread($id: ID!) {
  resolveReviewThread(input:{threadId:$id}) {thread {id}}
}`

type graphError string

func (e graphError) Error() string { return "GitHub GraphQL request failed: " + string(e) }
func (g gitHub) graph(ctx context.Context, query string, vars record, dest any) error {
	var response struct {
		Data   json.RawMessage
		Errors []struct{ Type string }
	}
	if err := g.api(ctx, http.MethodPost, "/graphql", nil, record{"query": query, "variables": vars}, &response); err != nil {
		return err
	}
	if len(response.Errors) > 0 {
		return graphError(response.Errors[0].Type)
	}
	if len(response.Data) == 0 || string(response.Data) == "null" {
		return errors.New("GitHub GraphQL response is incomplete")
	}
	return json.Unmarshal(response.Data, dest)
}

type cursorPage struct {
	HasNextPage bool
	EndCursor   string
}

func (p *cursorPage) advance(after *string) (bool, error) {
	if p == nil {
		return false, errors.New("GitHub pagination state missing")
	}
	if !p.HasNextPage {
		return false, nil
	}
	if p.EndCursor == "" || p.EndCursor == *after {
		return false, errors.New("GitHub pagination cursor did not advance")
	}
	*after = p.EndCursor
	return true, nil
}

type commentsPage struct {
	Nodes []struct {
		DatabaseID int64
		Body       string
		Author     ghUser
	}
	PageInfo *cursorPage
}
type reviewThread struct {
	ID       string
	Resolved bool
	markers  map[string]bool
}

var markerText = regexp.MustCompile(`<!-- logos (?:answer|reply|summary) [0-9]+(?: [0-9]+| chunk [0-9]+)? -->`)

func (g gitHub) reviewThreads(ctx context.Context, slug string, number int64) (map[int64]reviewThread, error) {
	owner, name, ok := strings.Cut(slug, "/")
	if !ok || !validSlug(slug) {
		return nil, errors.New("invalid review repository")
	}
	threads := map[int64]reviewThread{}
	var after string
	for range 20 {
		var data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID         string
							IsResolved bool
							Comments   commentsPage
						}
						PageInfo *cursorPage
					}
				}
			}
		}
		vars := record{"owner": owner, "name": name, "number": number, "after": nil}
		if after != "" {
			vars["after"] = after
		}
		if err := g.graph(ctx, threadQuery, vars, &data); err != nil {
			return nil, err
		}
		page := data.Repository.PullRequest.ReviewThreads
		for _, node := range page.Nodes {
			if node.ID == "" {
				return nil, errors.New("GitHub review thread has no identity")
			}
			if err := g.mapThread(ctx, threads, reviewThread{ID: node.ID, Resolved: node.IsResolved, markers: map[string]bool{}}, node.Comments); err != nil {
				return nil, err
			}
		}
		next, err := page.PageInfo.advance(&after)
		if err != nil {
			return nil, err
		}
		if !next {
			return threads, nil
		}
	}
	return nil, errors.New("review threads exceeded page limit")
}
func (g gitHub) mapThread(ctx context.Context, threads map[int64]reviewThread, t reviewThread, page commentsPage) error {
	var after string
	for i := 0; i < 20; i++ {
		for _, c := range page.Nodes {
			if c.DatabaseID <= 0 {
				continue
			}
			if _, present := threads[c.DatabaseID]; !present {
				threads[c.DatabaseID] = t
			}
			for _, mark := range markerText.FindAllString(c.Body, -1) {
				if g.ourMarker(c.Author.Login, c.Body, mark) {
					t.markers[mark] = true
				}
			}
		}
		next, err := page.PageInfo.advance(&after)
		if err != nil {
			return err
		}
		if !next {
			return nil
		}
		if i < 19 {
			var data struct {
				Node struct{ Comments commentsPage }
			}
			if err = g.graph(ctx, threadCommentsQuery, record{"id": t.ID, "after": after}, &data); err != nil {
				return err
			}
			page = data.Node.Comments
		}
	}
	return fmt.Errorf("review thread %s exceeded page limit", t.ID)
}
func (g gitHub) threadMarker(threads map[int64]reviewThread, comment int64, mark string) bool {
	return threads[comment].markers[mark]
}
