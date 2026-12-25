package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const cisaFeedURL = "https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json"

func (a *agentAPI) securityFeedBody(ctx context.Context, address string, github bool, out any) (http.Header, error) {
	deadline, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(deadline, http.MethodGet, address, nil)
	if e != nil {
		return nil, e
	}
	if github {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if token := os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, e := a.github.client.Do(req)
	if e != nil {
		return nil, e
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("advisory feed returned HTTP %d", resp.StatusCode)
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 20_000_001))
	if e != nil {
		return nil, e
	}
	if len(b) > 20_000_000 {
		return nil, fmt.Errorf("advisory feed exceeds size limit")
	}
	return resp.Header, json.Unmarshal(b, out)
}
func feedNext(link string) (string, error) {
	for _, part := range strings.Split(link, ",") {
		parts := strings.Split(part, ";")
		if len(parts) < 2 {
			continue
		}
		next := false
		for _, p := range parts[1:] {
			if strings.TrimSpace(p) == `rel="next"` {
				next = true
			}
		}
		if !next {
			continue
		}
		u, e := url.Parse(strings.Trim(strings.TrimSpace(parts[0]), "<>"))
		if e != nil || u.Query().Get("after") == "" {
			return "", fmt.Errorf("Advisory feed pagination has no cursor")
		}
		return u.Query().Get("after"), nil
	}
	return "", nil
}
func (d database) feedIncident(ctx context.Context, by string, body, source secMap) error {
	m, e := secValidate("incident", body)
	if e != nil {
		return e
	}
	_, e = d.secDo(ctx, func(s *secTransaction) any {
		row := s.incident(m, by, source, false)
		if by == "feed:cisa" && row != nil {
			s.exec(sqlAddExploitationEvidence, secMap{"id": row["id"], "evidence": secJSON(secMap{"cisa": source}), "item": secJSON(source)})
		}
		return nil
	})
	return e
}
func (a *agentAPI) fetchFeed(ctx context.Context, d database, name string, since time.Time) error {
	if name == "cisa" {
		var doc struct {
			Vulnerabilities []secMap `json:"vulnerabilities"`
		}
		if _, e := a.securityFeedBody(ctx, cisaFeedURL, false, &doc); e != nil {
			return e
		}
		if doc.Vulnerabilities == nil {
			return fmt.Errorf("CISA feed missing vulnerabilities")
		}
		for _, i := range doc.Vulnerabilities {
			date := secString(i["dateAdded"])
			if date == "" {
				return fmt.Errorf("CISA entry missing dateAdded")
			}
			if date < since.Format(time.DateOnly) {
				continue
			}
			m := secMap{"advisory_id": i["cveID"], "title": secTruncate(secString(i["vulnerabilityName"]), 300), "severity": "high", "known_exploited": true, "source_url": "https://www.cisa.gov/known-exploited-vulnerabilities-catalog", "summary": secTruncate(secString(i["shortDescription"])+"\nRequired action: "+secString(i["requiredAction"]), 16000), "importance": "CISA confirms exploitation in the wild. Determine exposure and prioritize containment."}
			if e := d.feedIncident(ctx, "feed:cisa", m, i); e != nil {
				return e
			}
		}
		return nil
	}
	query := url.Values{"type": {"reviewed"}, "severity": {"critical"}, "modified": {">=" + since.UTC().Format("2006-01-02T15:04:05-07:00")}, "per_page": {"100"}, "sort": {"updated"}, "direction": {"asc"}}
	for range 20 {
		var items []secMap
		h, e := a.securityFeedBody(ctx, "https://api.github.com/advisories?"+query.Encode(), true, &items)
		if e != nil {
			return e
		}
		for _, i := range items {
			if i["withdrawn_at"] != nil || i["severity"] != "critical" {
				continue
			}
			id := secString(i["cve_id"])
			if id == "" {
				id = secString(i["ghsa_id"])
			}
			title := secString(i["summary"])
			desc := secString(i["description"])
			if desc == "" {
				desc = title
			}
			refs := secList(i["references"])
			if len(refs) > 30 {
				refs = refs[:30]
			}
			if refs == nil {
				refs = []any{}
			}
			m := secMap{"advisory_id": id, "title": secTruncate(title, 300), "severity": "critical", "source_url": i["html_url"], "summary": secTruncate(desc, 16000), "importance": "GitHub-reviewed critical vulnerability; assess repository exposure before acting."}
			source := secMap{"ghsa_id": i["ghsa_id"], "vulnerabilities": secCO(i["vulnerabilities"], []any{}), "references": refs, "withdrawn_at": i["withdrawn_at"]}
			if e := d.feedIncident(ctx, "feed:github", m, source); e != nil {
				return e
			}
		}
		cursor, e := feedNext(h.Get("Link"))
		if e != nil || cursor == "" {
			return e
		}
		query.Set("after", cursor)
	}
	return fmt.Errorf("Advisory feed exceeded 20 pages; cursor not advanced")
}
func (a *agentAPI) pollFeeds(ctx context.Context, d database, now time.Time) error {
	for _, feed := range []string{"github", "cisa"} {
		v, e := d.secDo(ctx, func(s *secTransaction) any {
			p := secMap{"name": feed}
			row := s.one(sqlGetFeedCursor, p)
			last, _ := row["last_success"].(time.Time)
			if row["retry_since"] == nil && !last.IsZero() && now.Sub(last) < time.Hour {
				return nil
			}
			if last.IsZero() {
				last = now.Add(-7 * 24 * time.Hour)
			}
			p["since"] = last.Add(-time.Hour)
			return s.one(sqlStageFeedCursor, p)["retry_since"]
		})
		if e != nil {
			return e
		}
		if v == nil {
			continue
		}
		since := v.(time.Time)
		p := secMap{"name": feed, "success": now, "error": nil, "since": since}
		if e = a.fetchFeed(ctx, d, feed, since); e != nil {
			p["success"] = nil
			p["error"] = secTruncate(e.Error(), 1000)
		}
		_, e = d.secDo(ctx, func(s *secTransaction) any { return s.exec(sqlFinishFeed, p) })
		if e != nil {
			return e
		}
	}
	return nil
}
