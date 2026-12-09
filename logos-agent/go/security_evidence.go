package main

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"
)

func secCanonical(v any) string { return canonicalFact(v, "", false) }
func canonicalFact(v any, parent string, ordered bool) string {
	var b strings.Builder
	switch x := v.(type) {
	case int:
		return canonicalFact(int64(x), parent, ordered)
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			parts = append(parts, secCanonical(item))
		}
		if !ordered {
			slices.Sort(parts)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case []string:
		a := make([]any, len(x))
		for i, s := range x {
			a[i] = s
		}
		return canonicalFact(a, parent, ordered)
	case []secMap:
		a := make([]any, len(x))
		for i, s := range x {
			a[i] = s
		}
		return canonicalFact(a, parent, ordered)
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		b.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			receiptString(&b, k)
			b.WriteByte(':')
			b.WriteString(canonicalFact(x[k], k, parent == "firewall" && k == "rules"))
		}
		b.WriteByte('}')
		return b.String()
	default:
		receiptJSON(&b, v)
		return b.String()
	}
}
func secFingerprint(e secMap) string {
	body := secMerge(e, secMap{"advisory": secPick(secObj(e["advisory"]), "title")})
	sum := sha256.Sum256([]byte(secCanonical(body)))
	return hex.EncodeToString(sum[:])
}
func secWanted(keys []secPair) secMap {
	ids, p, v := []string{}, []string{}, []string{}
	for _, k := range keys {
		ids = append(ids, k[0])
		p = append(p, k[1])
		v = append(v, k[2])
	}
	return secMap{"advisories": pq.Array(ids), "packages": pq.Array(p), "versions": pq.Array(v)}
}
func secHostEvidence(h secMap) secMap {
	m := secMerge(secPick(h, "key", "kind", "groups", "kernel"), secMap{"os": secMap{"id": h["os_id"], "version_id": h["os_version_id"]}, "containers": []secMap{}})
	if h["firewall"] != nil {
		m["firewall"] = h["firewall"]
	}
	return m
}
func sortEvidence(rows []secMap) {
	slices.SortFunc(rows, func(a, b secMap) int { return strings.Compare(secCanonical(a), secCanonical(b)) })
}
func (s *secTransaction) evidence(keys []secPair, answers map[secPair]any) map[secPair]secMap {
	result := map[secPair]secMap{}
	if len(keys) == 0 {
		return result
	}
	found := s.rows(sqlFindSubjects, secWanted(keys))
	images, hosts, advisories := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, k := range keys {
		advisories[k[0]] = true
	}
	for _, f := range found {
		set := images
		if f["subject_kind"] == "host" {
			set = hosts
		}
		set[secString(f["subject_key"])] = true
	}
	imageHosts := map[string]map[string]secMap{}
	containers := s.rows(sqlFindImageHosts, secMap{"images": pq.Array(sortedSet(images))})
	peers := s.peerNetworks(containers)
	for _, row := range containers {
		img, h := secString(row["image_id"]), secString(row["key"])
		if imageHosts[img] == nil {
			imageHosts[img] = map[string]secMap{}
		}
		entry := imageHosts[img][h]
		if entry == nil {
			entry = secHostEvidence(row)
			imageHosts[img][h] = entry
		}
		entry["containers"] = append(entry["containers"].([]secMap), peers.container(row))
	}
	facts := map[string]secMap{}
	for _, h := range s.rows(sqlFindHostFacts, secMap{"hosts": pq.Array(sortedSet(hosts))}) {
		facts[secString(h["key"])] = secHostEvidence(h)
	}
	params := secMap{"ids": pq.Array(sortedSet(advisories))}
	kev := map[string]bool{}
	for _, x := range s.rows(sqlFindExploited, params) {
		kev[secString(x["advisory_id"])] = true
	}
	titles := map[string]secMap{}
	for _, x := range s.rows(sqlFindAdvisories, params) {
		titles[secString(x["advisory_id"])] = secPick(x, "title", "description")
	}
	subjects := map[secPair]map[[2]string]secMap{}
	for _, f := range found {
		p := pairOf(f)
		kind, key := secString(f["subject_kind"]), secString(f["subject_key"])
		idx := [2]string{kind, key}
		if subjects[p] == nil {
			subjects[p] = map[[2]string]secMap{}
		}
		sub := subjects[p][idx]
		if sub == nil {
			running := []secMap{}
			if kind == "image" {
				for _, h := range imageHosts[key] {
					sortEvidence(h["containers"].([]secMap))
					running = append(running, h)
				}
			} else if facts[key] != nil {
				running = append(running, facts[key])
			}
			slices.SortFunc(running, func(a, b secMap) int { return strings.Compare(secString(a["key"]), secString(b["key"])) })
			sub = secMap{"kind": kind, "key": key, "findings": []secMap{}, "hosts": running}
			subjects[p][idx] = sub
		}
		sub["findings"] = append(sub["findings"].([]secMap), secPick(f, "target", "fixed_version", "severity"))
	}
	matcher := noteMatcher{s.allNotes(), map[[3]string][]int64{}}
	for _, key := range keys {
		listing := []secMap{}
		for _, sub := range subjects[key] {
			sortEvidence(sub["findings"].([]secMap))
			listing = append(listing, sub)
		}
		slices.SortFunc(listing, func(a, b secMap) int {
			return cmp.Or(strings.Compare(secString(a["kind"]), secString(b["kind"])), strings.Compare(secString(a["key"]), secString(b["key"])))
		})
		answer := []secMap{}
		for _, a := range secDocs(answers[key]) {
			item := secPick(a, "question", "answer")
			h := secStrings(a["hosts"])
			slices.Sort(h)
			item["hosts"] = h
			answer = append(answer, item)
		}
		sortEvidence(answer)
		adv := titles[key[0]]
		if adv == nil {
			adv = secMap{"title": nil, "description": nil}
		}
		result[key] = secMap{"advisory_id": key[0], "package": key[1], "installed_version": key[2], "known_exploited": kev[key[0]], "advisory": adv, "subjects": listing, "answers": answer}
		if notes := matcher.evidence(listing); len(notes) > 0 {
			result[key]["notes"] = notes
		}
	}
	return result
}
func (s *secTransaction) syncPairs() int {
	rows := s.rows(sqlTrackedPairs, secMap{"assess_ranks": secRanks()})
	keys := make([]secPair, 0, len(rows))
	for _, r := range rows {
		k := pairOf(r)
		keys = append(keys, k)
		if r["id"] == nil {
			s.exec(sqlCreatePairs, secMap{"a": k[0], "p": k[1], "v": k[2]})
		}
	}
	if len(keys) == 0 {
		return 0
	}
	locked := s.rows(sqlLockPairs, secWanted(keys))
	keys = keys[:0]
	answers := map[secPair]any{}
	for _, r := range locked {
		k := pairOf(r)
		keys = append(keys, k)
		answers[k] = r["answers"]
	}
	e := s.evidence(keys, answers)
	requeued := 0
	for _, r := range locked {
		fp := secFingerprint(e[pairOf(r)])
		p := secMap{"id": r["id"], "fp": fp}
		if fp == r["evidence_fingerprint"] {
			if r["status"] == "rated" && r["rated_fingerprint"] != fp {
				s.exec(sqlRequeueExpired, p)
				requeued++
			}
			continue
		}
		if r["status"] == "analyzing" {
			s.exec(sqlRequeueOverride, p)
		} else {
			s.exec(sqlRequeueChanged, p)
			requeued++
		}
		if r["override"] != nil {
			s.event(true, r["id"], "override_cleared", "LogosOSSAgent", secMap{"override": r["override"]})
		}
	}
	return requeued
}
func (s *secTransaction) fleetAction(req securityInput) any {
	values := secMap{"id": req.id}
	var q string
	switch req.action {
	case "answer":
		q = sqlLockFleetAssessment
	case "override":
		q = sqlLockOverride
	case "clearOverride":
		q = sqlLockExistingOverride
	case "fleetHistory":
		q = sqlHasAssessment
	}
	row := s.one(q, values)
	if row == nil {
		s.fail(404, "Assessment not found")
		return nil
	}
	ok := secMap{"ok": true}
	now := time.Now().UTC()
	switch req.action {
	case "fleetHistory":
		return s.rows(sqlFleetHistory, values)
	case "clearOverride":
		if row["override"] == nil {
			s.fail(409, "The assessment has no override")
			return nil
		}
		s.exec(sqlRemoveOverride, values)
		s.event(true, req.id, "override_removed", req.by, secMap{"override": row["override"]})
	case "override":
		k := pairOf(row)
		answer := s.one(sqlFindAnswers, secMap{"a": k[0], "p": k[1], "v": k[2]})
		e := s.evidence([]secPair{k}, map[secPair]any{k: answer["answers"]})[k]
		fp := row["evidence_fingerprint"]
		requeue := false
		if len(e["subjects"].([]secMap)) > 0 {
			fp = secFingerprint(e)
			requeue = fp != row["evidence_fingerprint"] && row["status"] != "analyzing"
		}
		override := secMerge(req.body, secMap{"by": req.by, "at": now})
		s.exec(sqlSaveOverride, secMap{"id": req.id, "fp": fp, "requeue": requeue, "override": secJSON(override)})
		s.event(true, req.id, "override", req.by, override)
	case "answer":
		var match secMap
		for _, v := range secDocs(secObj(row["report"])["questions"]) {
			if strings.TrimSpace(secString(v["question"])) == req.body["question"] {
				match = v
				break
			}
		}
		if match == nil {
			s.fail(422, "Answer one of the current questions")
			return nil
		}
		hosts := secStrings(match["hosts"])
		slices.Sort(hosts)
		entry := secMerge(req.body, secMap{"hosts": hosts, "by": req.by, "at": now})
		s.exec(sqlRecordAnswer, secMap{"id": req.id, "entry": secJSON([]secMap{entry})})
		s.event(true, req.id, "answered", req.by, req.body)
	}
	return ok
}
