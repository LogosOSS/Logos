package main

import (
	"context"
	"fmt"
	"log"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
	"logos.local/agent/prompts"
)

const securityAuthor = "LogosOSSAgent"

var secActive = []string{"queued", "starting", "running", "paused", "finalizing"}

func (d database) secRead(ctx context.Context, q string, p secMap) ([]secMap, error) {
	v, e := d.secDo(ctx, func(s *secTransaction) any { return s.rows(q, p) })
	if e != nil {
		return nil, e
	}
	return v.([]secMap), nil
}
func (a *agentAPI) runSecurityPoller(ctx context.Context, d database) {
	if !secEnabled("LOGOS_AGENT_SECURITY_ENABLED") {
		return
	}
	var cleaned time.Time
	a.securityState.loop(ctx, 5*time.Minute, func(ctx context.Context) (int, error) {
		err := a.reconcileSecurity(ctx, d)
		if err != nil {
			return 0, err
		}
		if err = a.reconcileFleet(ctx, d); err != nil {
			log.Print("Could not reconcile fleet assessments")
		}
		now := time.Now().UTC()
		if secEnabled("LOGOS_AGENT_SECURITY_FEEDS_ENABLED") {
			if e := a.pollFeeds(ctx, d, now); e != nil {
				return 0, e
			}
		}
		if _, err = d.secDo(ctx, func(s *secTransaction) any { return s.exec(sqlEnsureAssessments, nil) }); err != nil {
			return 0, err
		}
		rows, err := d.secRead(ctx, sqlDueAssessments, nil)
		if err != nil {
			return 0, err
		}
		for _, r := range rows {
			if e := a.queueAssessment(ctx, d, r); e != nil {
				return 0, e
			}
		}
		if _, err = d.secDo(ctx, func(s *secTransaction) any { return s.syncPairs() }); err != nil {
			log.Print("Could not sync fleet assessments")
		}
		if err = a.queueFleet(ctx, d); err != nil {
			log.Print("Could not select or queue fleet assessments")
		}
		if cleaned.IsZero() || now.Sub(cleaned) >= time.Hour {
			if _, err = d.secDo(ctx, func(s *secTransaction) any { s.cleanupFleet(now); return nil }); err == nil {
				cleaned = now
			} else {
				log.Print("Could not run fleet retention")
			}
		}
		return 0, nil
	})
}
func (a *agentAPI) upstream(ctx context.Context, incident, report secMap) []secMap {
	seen := map[string]bool{}
	out := []secMap{}
	token := os.Getenv("LOGOS_AGENT_GITHUB_TOKEN")
	for _, slug := range append(secStrings(incident["upstream_repositories"]), secStrings(report["upstream_repositories"])...) {
		n, e := secSlug(slug)
		if e != nil {
			continue
		}
		slug = secString(n)
		if seen[slug] {
			continue
		}
		if len(seen) == 10 {
			break
		}
		seen[slug] = true
		var release secMap
		row := secMap{"repository": slug}
		if e := a.github.read(ctx, "/repos/"+slug+"/releases/latest", token, &release); e != nil {
			row["error"] = secTruncate(e.Error(), 400)
		} else {
			row["tag"] = release["tag_name"]
			row["published_at"] = release["published_at"]
			row["url"] = release["html_url"]
			row["notes"] = secTruncate(secString(release["body"]), 8000)
		}
		out = append(out, row)
	}
	ghsa := secString(secObj(incident["source_data"])["ghsa_id"])
	if strings.HasPrefix(ghsa, "GHSA-") && secLegacyID.MatchString(ghsa) {
		var adv secMap
		row := secMap{"advisory": ghsa}
		if e := a.github.read(ctx, "/advisories/"+url.PathEscape(ghsa), token, &adv); e != nil {
			row["error"] = secTruncate(e.Error(), 400)
		} else {
			row["vulnerabilities"] = secCO(adv["vulnerabilities"], []any{})
			row["withdrawn_at"] = adv["withdrawn_at"]
		}
		out = append(out, row)
	}
	return out
}
func (a *agentAPI) queueAssessment(ctx context.Context, d database, r secMap) error {
	fix := r["status"] == "fix_available" && r["revision"] == r["incident_revision"]
	prompt, target, kind := prompts.SecurityAnalysis, "analyzing", "security-analysis"
	if fix {
		prompt, target, kind = prompts.SecurityFix, "remediating", "security-fix"
	}
	incident, report := secObj(r["incident"]), secObj(r["report"])
	task := prompt + "\nEvidence snapshot:\n" + secJSON(secMap{"incident": incident, "previous_assessment": report, "upstream": a.upstream(ctx, incident, report), "image_scans": r["scans"]})
	_, e := d.secDo(ctx, func(s *secTransaction) any {
		cur := s.one(sqlClaimAssessment, r)
		if cur == nil || cur["status"] != r["status"] || cur["updated_at"] != r["updated_at"] {
			return nil
		}
		rev := s.one(sqlReadRevision, secMap{"id": r["incident_id"]})["revision"]
		if rev != r["incident_revision"] {
			return nil
		}
		sid := s.one(sqlAllocateSessionId, nil)["nextval"]
		name := fmt.Sprintf("security-%v-%v", r["id"], sid)
		workspace := s.one(sqlMakeWorkspace, secMap{"name": name, "branch": r["branch"], "volume": "logos_agent_ws_" + name})
		slug := secString(r["repo_slug"])
		if _, err := secSlug(slug); err != nil {
			s.err = err
			return nil
		}
		s.exec(sqlMakeAssessmentSession, secMap{"session": sid, "workspace": workspace["id"], "task": task, "fix": fix, "no_push": !fix, "kind": kind, "ref": fmt.Sprintf("security:%v:%v", r["id"], sid), "url": "https://github.com/" + slug + ".git", "slug": slug, "verification_command": r["verification_command"]})
		s.exec(sqlAssignSession, secMap{"status": target, "session": sid, "revision": rev, "id": r["id"]})
		s.event(false, r["id"], target, securityAuthor, secMap{"session_id": sid, "revision": rev})
		return nil
	})
	return e
}
func (a *agentAPI) reconcileSecurity(ctx context.Context, d database) error {
	var after int64
	for {
		rows, e := d.secRead(ctx, sqlCompletedAssessments, secMap{"after_id": after})
		if e != nil {
			return e
		}
		if len(rows) == 0 {
			return nil
		}
		for _, row := range rows {
			if e = a.reconcileIncident(ctx, d, row); e != nil {
				log.Print("Could not reconcile security assessment")
			}
		}
		after = rows[len(rows)-1]["id"].(int64)
	}
}
func (a *agentAPI) reconcileIncident(ctx context.Context, d database, r secMap) error {
	if slices.Contains(secActive, secString(r["session_status"])) {
		return nil
	}
	target := secString(r["status"])
	var problem any
	report, link := r["report"], r["pr_url"]
	delay := 6 * time.Hour
	switch {
	case target == "pr_open":
		slug := secString(r["repo_slug"])
		prefix := "https://github.com/" + slug + "/pull/"
		linkText := secString(link)
		valid := len(linkText) > len(prefix) && strings.EqualFold(linkText[:len(prefix)], prefix)
		var n int64
		var err error
		if valid {
			n, err = strconv.ParseInt(linkText[len(prefix):], 10, 64)
			_, slugErr := secSlug(slug)
			valid = err == nil && n > 0 && slugErr == nil
		}
		if !valid {
			target, problem = "failed", "Invalid pull request URL"
		} else {
			var pull secMap
			if err := a.github.read(ctx, "/repos/"+slug+"/pulls/"+strconv.FormatInt(n, 10), os.Getenv("LOGOS_AGENT_GITHUB_TOKEN"), &pull); err != nil {
				return err
			}
			if pull["merged"] == true {
				target = "awaiting_deployment"
			} else if pull["state"] == "closed" {
				target, problem = "action_required", "Pull request closed without merging; review the remediation"
			} else {
				return nil
			}
		}
	case r["session_status"] != "succeeded":
		target = "failed"
		problem = secTruncate(secString(secCO(secEmptyNull(r["session_error"]), "Session ended or disappeared without a valid result")), 2000)
		link = r["session_pr_url"]
	case target == "remediating":
		link = r["session_pr_url"]
		if secString(link) != "" {
			target = "pr_open"
		} else {
			target, problem = "action_required", "No remediation PR was produced; inspect the session and recheck"
		}
	default:
		sid, _ := r["session_id"].(int64)
		evidence, err := a.securityArtifact(ctx, sid, secString(r["worker_id"]), "incident", true)
		var parsed secMap
		if err == nil {
			parsed, err = validateIncidentReport(evidence)
		}
		if err != nil {
			target = "failed"
			problem = secTruncate("Invalid assessment evidence: "+err.Error(), 2000)
		} else {
			report = parsed
			target = secString(parsed["outcome"])
			if target == "fix_available" {
				delay = 0
			} else if target == "not_affected" {
				delay = 24 * time.Hour
			}
		}
	}
	_, e := d.secDo(ctx, func(s *secTransaction) any {
		p := secMap{"id": r["id"], "status": target, "previous": r["status"], "session": r["session_id"], "report": secJSON(report), "pr": link, "error": problem, "next_check": time.Now().UTC().Add(delay)}
		if s.one(sqlFinishAssessment, p) != nil {
			s.event(false, r["id"], target, securityAuthor, secMap{"report": report, "error": problem, "pr_url": link})
		}
		return nil
	})
	return e
}
func (s *secTransaction) cleanupFleet(now time.Time) {
	cutoff := now.AddDate(0, 0, -30)
	gone := []string{}
	for _, r := range s.rows(sqlLockExpiredHosts, secMap{"cutoff": cutoff}) {
		gone = append(gone, secString(r["key"]))
	}
	p := secMap{"keys": pq.Array(gone)}
	s.exec(sqlDeleteHostFindings, p)
	s.exec(sqlDeleteHostScans, p)
	s.exec(sqlDeleteExpiredHosts, p)
	const noLive = `NOT EXISTS(SELECT 1 FROM security_fleet_containers c JOIN security_fleet_hosts h ON h.key=c.host_key WHERE h.removed_at IS NULL AND c.image_id=`
	imgs := []string{}
	for _, r := range s.rows(`DELETE FROM security_fleet_images i WHERE `+noLive+`i.image_id) AND COALESCE(i.last_used_at,i.scanned_at,i.findings_scanned_at,'-infinity') < :cutoff RETURNING image_id`, secMap{"cutoff": cutoff}) {
		imgs = append(imgs, secString(r["image_id"]))
	}
	s.exec(`DELETE FROM security_fleet_findings f WHERE subject_kind='image' AND (subject_key=ANY(:images) OR (NOT EXISTS(SELECT 1 FROM security_fleet_images i WHERE i.image_id=f.subject_key) AND `+noLive+`f.subject_key) AND f.scanned_at<:cutoff))`, secMap{"images": pq.Array(imgs), "cutoff": cutoff})
	expired := []int64{}
	for _, r := range s.rows(sqlLockExpiredAssessments, nil) {
		var mark string
		if r["present"] == true && r["mark"] == "absent" {
			mark = "present"
		} else if r["present"] != true && r["mark"] != "absent" {
			mark = "absent"
		} else if t, ok := r["marked_at"].(time.Time); ok && r["present"] != true && t.Before(now.AddDate(0, 0, -90)) && r["status"] != "analyzing" {
			expired = append(expired, r["id"].(int64))
		}
		if mark != "" {
			s.exec(sqlRecordFleetEvent, secMap{"id": r["id"], "status": mark, "detail": "{}", "by": securityAuthor, "at": now})
		}
	}
	s.exec(sqlDeleteExpiredAssessments, secMap{"ids": pq.Array(expired)})
}
