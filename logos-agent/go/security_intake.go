package main

import (
	"cmp"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

func sortedSet(m map[string]bool) []string {
	r := make([]string, 0, len(m))
	for k := range m {
		r = append(r, k)
	}
	slices.Sort(r)
	return r
}
func sortContainers(rows []secMap) {
	slices.SortFunc(rows, func(a, b secMap) int { return cmp.Compare(secString(a["name"]), secString(b["name"])) })
}
func (s *secTransaction) inventory(body secMap) any {
	src := body["source"]
	at := body["observed_at"].(time.Time)
	m := secMap{"source": src, "at": at, "complete": body["complete"]}
	s.exec(sqlCreateSource, m)
	last, _ := s.one(sqlLockSource, m)["last_observed_at"].(time.Time)
	if at.Before(last) {
		s.fail(409, "Snapshot is older than the last accepted one")
		return nil
	}
	if at.Equal(last) {
		return secMap{"added": 0, "updated": 0, "removed": 0, "unchanged": true}
	}
	hosts := secDocs(body["hosts"])
	keys := make([]string, 0, len(hosts))
	for _, h := range hosts {
		keys = append(keys, secString(h["key"]))
	}
	m["keys"] = pq.Array(keys)
	old := map[string]secMap{}
	for _, r := range s.rows(sqlLockInventoryHosts, m) {
		old[secString(r["key"])] = r
	}
	containers := map[string][]secMap{}
	for _, r := range s.rows(sqlSelectInventoryContainers, m) {
		key := secString(r["host_key"])
		delete(r, "host_key")
		containers[key] = append(containers[key], r)
	}
	used := map[string]bool{}
	added, updated := 0, 0
	for _, h := range hosts {
		key := secString(h["key"])
		prev := old[key]
		incoming := secDocs(h["containers"])
		stored := containers[key]
		sortContainers(incoming)
		sortContainers(stored)
		sameContainers := reflect.DeepEqual(incoming, stored)
		v := secPick(h, "key", "kind", "display_name", "groups", "inventory_ref", "coverage", "coverage_reason")
		v["source"] = src
		facts := secPick(h, "os", "kernel", "packages", "docker")
		if h["firewall"] != nil {
			facts["firewall"] = h["firewall"]
		}
		v["facts"] = facts
		changed := !sameContainers || prev == nil || prev["removed_at"] != nil
		for k, value := range v {
			if !reflect.DeepEqual(prev[k], value) {
				changed = true
				break
			}
		}
		if prev == nil {
			added++
		} else if changed {
			updated++
		}
		v["changed"] = changed
		v["observed_at"] = at
		v["facts"] = secJSON(v["facts"])
		v["groups"] = secJSON(v["groups"])
		s.exec(sqlSaveInventoryHost, v)
		for _, c := range incoming {
			used[secString(c["image_id"])] = true
		}
		if prev != nil && sameContainers {
			continue
		}
		s.exec(sqlClearContainers, v)
		for _, c := range incoming {
			s.exec(sqlSaveContainer, secMerge(c, secMap{"host_key": key, "repo_digests": secJSON(c["repo_digests"]), "published_ports": secNullableJSON(c["published_ports"]), "networks": secNullableJSON(c["networks"])}))
		}
	}
	var removed int64
	if body["complete"] == true {
		removed = s.exec(sqlRemoveMissingHosts, m)
	}
	for _, img := range secDocs(body["images"]) {
		s.exec(sqlSaveInventoryImage, secMerge(img, secMap{"repositories": secJSON(img["repositories"])}))
	}
	if len(used) > 0 {
		s.exec(sqlTouchUsedImages, secMap{"ids": pq.Array(sortedSet(used)), "at": at})
	}
	s.exec(sqlUpdateSource, m)
	return secMap{"added": added, "updated": updated, "removed": removed, "unchanged": false}
}

var secLegacyID = regexp.MustCompile(`^(CVE-[0-9]{4}-[0-9]+|GHSA-[A-Za-z0-9-]+)$`)

func secEmptyNull(v any) any {
	if v == "" {
		return nil
	}
	return v
}
func secTruncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
func (s *secTransaction) scan(r securityInput) any {
	b := r.body
	key, kind := b["image_digest"], "image"
	if b["host"] != nil {
		key = b["host"]
		kind = "host"
	}
	at := b["scanned_at"].(time.Time)
	repo := b["repository_id"]
	params := secMap{"key": key, "kind": kind, "at": at, "repo": repo}
	findings := map[[4]string]secMap{}
	advisories := map[string]secMap{}
	important := map[string][]secMap{}
	var order []string
	for _, result := range secDocs(secObj(b["report"])["Results"]) {
		target := secString(result["Target"])
		for _, item := range secDocs(result["Vulnerabilities"]) {
			advisory := secString(item["VulnerabilityID"])
			p := secString(item["PkgName"])
			v := secString(item["InstalledVersion"])
			fixed := secEmptyNull(item["FixedVersion"])
			sev := item["Severity"]
			findings[[4]string{advisory, p, v, target}] = secMerge(params, secMap{"advisory": advisory, "package": p, "installed": v, "fixed": fixed, "severity": sev, "target": target})
			if item["Title"] != "" || item["Description"] != "" {
				advisories[advisory] = secMap{"id": advisory, "title": item["Title"], "description": item["Description"]}
			}
			if repo != nil && sev == "CRITICAL" && secLegacyID.MatchString(advisory) {
				id := strings.ToUpper(advisory)
				if len(important[id]) == 0 {
					order = append(order, id)
				}
				important[id] = append(important[id], secMap{"target": target, "package": p, "installed_version": v, "fixed_version": fixed, "title": item["Title"], "description": item["Description"]})
			}
		}
	}
	if len(important) > 100 {
		s.fail(422, "Import at most 100 critical vulnerabilities per request")
		return nil
	}
	if repo != nil && s.one(sqlCheckRepository, secMap{"id": repo}) == nil {
		s.fail(422, "Register the repository before importing its scan")
		return nil
	}
	var last time.Time
	if kind == "image" {
		s.exec(sqlCreateScanImage, params)
		last, _ = s.one(sqlLockImageScan, params)["findings_scanned_at"].(time.Time)
	} else {
		s.exec(sqlCreateHostScan, params)
		last, _ = s.one(sqlLockHostScan, params)["scanned_at"].(time.Time)
	}
	stored := 0
	if at.After(last) {
		s.exec(sqlClearFindings, params)
		for _, v := range findings {
			s.exec(sqlSaveFinding, v)
		}
		for _, v := range advisories {
			s.exec(sqlSaveAdvisory, v)
		}
		if kind == "image" {
			s.exec(sqlMarkImageScan, params)
		} else {
			s.exec(sqlMarkHostScan, params)
		}
		stored = len(findings)
	} else if at.Before(last) && repo == nil {
		s.fail(409, "Scan is older than the last accepted one")
		return nil
	} else if at.Equal(last) && repo != nil {
		s.exec(sqlLinkScanImage, params)
	}
	ids := []any{}
	for _, id := range order {
		first := important[id][0]
		title := secString(first["title"])
		if title == "" {
			title = "Critical vulnerability " + id
		}
		sum := secString(first["description"])
		if sum == "" {
			sum = fmt.Sprintf("Trivy reported critical vulnerability %s; validate exposure.", id)
		}
		src := "https://github.com/advisories/" + id
		if strings.HasPrefix(id, "CVE-") {
			src = "https://nvd.nist.gov/vuln/detail/" + id
		}
		body, err := secValidate("incident", secMap{"advisory_id": id, "title": secTruncate(title, 300), "summary": secTruncate(sum, 16000), "severity": "critical", "source_url": src, "importance": "Critical image scan finding. Verify package reachability and runtime exposure before remediation."})
		if err != nil {
			s.fail(422, err.Error())
			return nil
		}
		row := s.incident(body, "scanner:trivy", secMap{}, false)
		incident := row["id"]
		ids = append(ids, incident)
		changed := s.one(sqlSaveScanObservation, secMap{"incident": incident, "repo": repo, "digest": key, "scanned": at, "findings": secJSON(important[id]), "by": r.by})
		if changed != nil {
			s.exec(sqlAdvanceIncidentRevision, secMap{"id": incident})
		}
	}
	return secMap{"stored": stored, "unchanged": !at.After(last), "incident_ids": ids, "accepted": len(ids)}
}
