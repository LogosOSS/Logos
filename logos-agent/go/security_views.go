package main

import (
	"cmp"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

type secPair [3]string

func pairOf(row secMap) secPair {
	return secPair{secString(row["advisory_id"]), secString(row["package"]), secString(row["installed_version"])}
}
func secRanks() any {
	r := []int64{5}
	for _, s := range strings.Split(setting("LOGOS_AGENT_FLEET_ASSESS_SEVERITIES", "CRITICAL,HIGH"), ",") {
		i := slices.Index(secSeverities, strings.ToUpper(strings.TrimSpace(s)))
		if i >= 0 && !slices.Contains(r, int64(i+1)) {
			r = append(r, int64(i+1))
		}
	}
	return pq.Array(r)
}
func pairState(row secMap) secMap {
	var effective any
	if row["rating"] != nil && row["rated_fingerprint"] == row["evidence_fingerprint"] {
		effective = row["rating"]
	}
	if override := secObj(row["override"]); len(override) > 0 {
		effective = override["rating"]
	}
	rated := effective != nil
	rank, ok := row["rank"].(int64)
	if !ok {
		rank, _ = intArg(row["rank"])
	}
	if !rated && (rank == 5 || row["known_exploited"] == true) {
		effective = "unconfirmed"
	}
	report := secObj(row["report"])
	return secMap{"effective_rating": effective, "rated": rated, "pending": row["assessed"] == true && !rated, "assessment_id": row["id"], "status": row["status"], "since": row["created_at"], "rationale": report["rationale"], "recommended_action": report["recommended_action"], "questions": secCO(report["questions"], []any{}), "affected_hosts": secCO(report["affected_hosts"], []any{}), "answers": secCO(row["answers"], []any{}), "override": row["override"], "session_id": row["session_id"]}
}
func imageStatus(m secMap) string {
	switch {
	case m["scan"] == nil:
		return "not_listed"
	case m["scan"] == "gap":
		return "gap"
	case m["findings_scanned_at"] != nil:
		return "scanned"
	default:
		return "not_reported"
	}
}
func containerSummary(m secMap) secMap {
	x := secPick(m, "name", "image_id", "image_ref")
	x["image_status"] = imageStatus(m)
	return x
}

var secClasses = []string{"critical", "relevant", "clean", "unknown"}

func countMap(keys []string) map[string]int {
	m := map[string]int{}
	for _, k := range keys {
		m[k] = 0
	}
	return m
}
func hostSummary(h secMap, containers, pairs []secMap) secMap {
	var packages any
	if h["has_packages"] == true {
		packages = "not_reported"
		if h["packages_scanned_at"] != nil {
			packages = "scanned"
		}
	}
	full := h["coverage"] == "ok" && packages != "not_reported"
	for _, c := range containers {
		if c["image_status"] != "scanned" {
			full = false
		}
	}
	counts := countMap(secRatings)
	counts["pending"] = 0
	for _, p := range pairs {
		if k := secString(p["effective_rating"]); k != "" {
			counts[k]++
		}
		if p["pending"] == true {
			counts["pending"]++
		}
	}
	class := "clean"
	switch {
	case counts["urgent"]+counts["unconfirmed"] > 0:
		class = "critical"
	case !full:
		class = "unknown"
	case counts["relevant"] > 0:
		class = "relevant"
	}
	if containers == nil {
		containers = []secMap{}
	}
	return secMerge(secPick(h, "key", "display_name", "kind", "groups", "coverage", "coverage_reason"), secMap{"class": class, "fully_scanned": full, "packages_scan": packages, "counts": counts, "containers": containers})
}

type secFleet struct {
	hosts, containers, removed []secMap
	pairs                      map[secPair]secMap
}

const fleetSnapshotSQL = `SELECT
 COALESCE((SELECT json_agg(q) FROM (` + sqlFleetPairs + `) q),'[]') AS pairs,
 COALESCE((SELECT json_agg(q) FROM (` + sqlFleetContainers + `) q),'[]') AS containers,
 COALESCE((SELECT json_agg(q) FROM (` + sqlFleetHosts + `) q),'[]') AS hosts,
 COALESCE((SELECT json_agg(q) FROM (` + sqlRemovedHosts + `) q),'[]') AS removed`

func (s *secTransaction) loadFleet() secFleet {
	f := secFleet{hosts: []secMap{}, pairs: map[secPair]secMap{}}
	// The four row sets describe one inventory snapshot.
	row := s.one(fleetSnapshotSQL, secMap{"assess_ranks": secRanks()})
	tracked := secDocs(row["pairs"])
	f.containers = secDocs(row["containers"])
	f.removed = secDocs(row["removed"])
	if f.removed == nil {
		f.removed = []secMap{}
	}
	containers := map[string][]secMap{}
	images := map[string][]string{}
	for _, c := range f.containers {
		h := secString(c["host_key"])
		img := secString(c["image_id"])
		containers[h] = append(containers[h], containerSummary(c))
		images[img] = append(images[img], h)
	}
	byHost := map[string][]secMap{}
	for _, t := range tracked {
		p := pairState(t)
		f.pairs[pairOf(t)] = p
		hosts := map[string]bool{}
		for _, h := range secStrings(t["hosts"]) {
			hosts[h] = true
		}
		for _, img := range secStrings(t["images"]) {
			for _, h := range images[img] {
				hosts[h] = true
			}
		}
		for h := range hosts {
			byHost[h] = append(byHost[h], p)
		}
	}
	for _, h := range secDocs(row["hosts"]) {
		key := secString(h["key"])
		f.hosts = append(f.hosts, hostSummary(h, containers[key], byHost[key]))
	}
	slices.SortFunc(f.hosts, func(a, b secMap) int {
		class := func(h secMap) int { return slices.Index(secClasses, secString(h["class"])) }
		armed := func(h secMap) int {
			if h["class"] != "critical" {
				return 0
			}
			c := h["counts"].(map[string]int)
			return c["urgent"] + c["unconfirmed"]
		}
		return cmp.Or(cmp.Compare(class(a), class(b)), cmp.Compare(armed(b), armed(a)), cmp.Compare(secString(a["key"]), secString(b["key"])))
	})
	return f
}
func (f secFleet) gaps() []secMap {
	type gap struct {
		m           secMap
		hosts, refs map[string]bool
	}
	byImage := map[string]*gap{}
	for _, c := range f.containers {
		status := imageStatus(c)
		if status == "scanned" {
			continue
		}
		id := secString(c["image_id"])
		item := byImage[id]
		if item == nil {
			item = &gap{secMap{"image_id": id, "status": status, "gap_reason": c["gap_reason"], "repositories": secCO(c["repositories"], []string{})}, map[string]bool{}, map[string]bool{}}
			byImage[id] = item
		}
		item.hosts[secString(c["host_key"])] = true
		if ref := secString(c["image_ref"]); ref != "" {
			item.refs[ref] = true
		}
	}
	result := []secMap{}
	for _, g := range byImage {
		g.m["hosts"] = sortedSet(g.hosts)
		g.m["image_refs"] = sortedSet(g.refs)
		result = append(result, g.m)
	}
	slices.SortFunc(result, func(a, b secMap) int { return cmp.Compare(secString(a["image_id"]), secString(b["image_id"])) })
	return result
}
func (s *secTransaction) configurationRepo() (secMap, any) {
	team, err := strconv.ParseInt(os.Getenv("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID"), 10, 64)
	if err != nil || team <= 0 {
		return nil, "no_ingest_team"
	}
	rows := s.rows(`SELECT tr.id,tr.repo_slug,tr.repo_url,tr.branch,EXISTS(SELECT FROM team_repository_credentials c WHERE c.team_repository_id=tr.id AND c.revoked_at IS NULL AND coalesce(c.encrypted_private_key,'')<>'') AS keyed
	FROM team_repositories tr WHERE team_id=:team ORDER BY id LIMIT 2`, secMap{"team": team})
	switch len(rows) {
	case 0:
		return nil, "no_link"
	case 1:
		if rows[0]["keyed"] == true {
			return rows[0], nil
		}
		return nil, "no_key"
	default:
		return nil, "several_links"
	}
}

func (s *secTransaction) fleetView(r securityInput) any {
	if r.action == "host" {
		return s.detail(r.key)
	}
	f := s.loadFleet()
	counts := countMap(secClasses)
	for _, h := range f.hosts {
		counts[secString(h["class"])]++
	}
	pending, failed := 0, 0
	var oldest *time.Time
	ratings := countMap(secRatings)
	armed := []secMap{}
	for key, p := range f.pairs {
		rating := secString(p["effective_rating"])
		if rating != "" {
			ratings[rating]++
		}
		if p["pending"] == true {
			pending++
			if t, err := time.Parse(time.RFC3339Nano, secString(p["since"])); err == nil && (oldest == nil || t.Before(*oldest)) {
				oldest = &t
			}
		}
		if p["status"] == "failed" {
			failed++
		}
		if rating == "urgent" || rating == "unconfirmed" {
			armed = append(armed, secMap{"advisory_id": key[0], "package": key[1], "installed_version": key[2], "rating": rating, "rated": p["rated"], "since": p["since"]})
		}
	}
	if r.action == "fleet" {
		counts["pending"] = pending
		repo, reason := s.configurationRepo()
		var link any
		if repo != nil {
			link = secPick(repo, "repo_slug", "branch")
		}
		return secMap{"counts": counts, "hosts": f.hosts, "gaps": f.gaps(), "removed": f.removed, "configuration_repository": link, "configuration_reason": reason}
	}
	slices.SortFunc(armed, func(a, b secMap) int {
		for _, k := range []string{"rated", "rating"} {
			if a[k] != b[k] {
				if a[k] == true || a[k] == "urgent" {
					return -1
				}
				return 1
			}
		}
		x, y := pairOf(a), pairOf(b)
		return slices.Compare(x[:], y[:])
	})
	n := len(armed)
	if n > 1000 {
		armed = armed[:1000]
	}
	counts["total"] = len(f.hosts)
	return secMap{"generated_at": time.Now().UTC(), "hosts": counts, "ratings": ratings, "pending": pending, "oldest_pending_since": oldest, "failed": failed, "armed_total": n, "armed_truncated": n > 1000, "armed": armed}
}
func (s *secTransaction) detail(key string) any {
	values := secMap{"key": key, "assess_ranks": secRanks()}
	h := s.one(sqlDetailHost, values)
	if h == nil {
		s.fail(404, "Host not found")
		return nil
	}
	rows := s.rows(sqlDetailContainers, values)
	findings := s.rows(sqlDetailFindings, values)
	tracked := s.rows(sqlDetailPairs, values)
	pairs := map[secPair]secMap{}
	states := []secMap{}
	for _, row := range tracked {
		p := pairState(row)
		pairs[pairOf(row)] = p
		states = append(states, p)
	}
	containers, brief := []secMap{}, []secMap{}
	names := map[string][]string{}
	for _, c := range rows {
		id := secString(c["image_id"])
		names[id] = append(names[id], secString(c["name"]))
		b := containerSummary(c)
		brief = append(brief, b)
		im := secPick(c, "gap_reason", "repositories", "scanned_at", "findings_scanned_at", "repository_id")
		im["repositories"] = secCO(im["repositories"], []any{})
		d := secMerge(b, secPick(c, "compose_project", "compose_service", "repo_digests"))
		d["image"] = im
		containers = append(containers, d)
	}
	for i, f := range findings {
		p := pairs[pairOf(f)]
		if p == nil {
			p = pairState(nil)
		}
		state := secPick(p, "effective_rating", "rated", "pending", "assessment_id", "status", "rationale", "recommended_action", "questions", "affected_hosts", "answers", "override", "session_id")
		f = secMerge(f, state)
		f["containers"] = []string{}
		if n := names[secString(f["subject_key"])]; f["subject_kind"] == "image" && n != nil {
			f["containers"] = n
		}
		findings[i] = f
	}
	rank := func(m secMap) int {
		i := slices.Index(secRatings, secString(m["effective_rating"]))
		if i < 0 {
			return len(secRatings)
		}
		return i
	}
	slices.SortFunc(findings, func(a, b secMap) int {
		if n := cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(slices.Index(secSeverities, secString(b["severity"])), slices.Index(secSeverities, secString(a["severity"])))); n != 0 {
			return n
		}
		for _, k := range []string{"advisory_id", "package", "installed_version", "subject_kind", "subject_key", "target"} {
			if n := strings.Compare(secString(a[k]), secString(b[k])); n != 0 {
				return n
			}
		}
		return 0
	})
	entry := hostSummary(h, brief, states)
	delete(entry, "containers")
	if h["removed_at"] != nil {
		for _, k := range []string{"class", "fully_scanned", "packages_scan", "counts"} {
			entry[k] = nil
		}
	}
	entry = secMerge(entry, secPick(h, "inventory_ref", "os", "kernel", "docker", "observed_at", "removed_at", "updated_at", "packages_scanned_at"))
	return secMap{"host": entry, "containers": containers, "findings": findings}
}
