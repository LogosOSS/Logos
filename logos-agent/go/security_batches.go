package main

import (
	"cmp"
	"context"
	"fmt"
	"log"
	"maps"
	"slices"
	"sort"

	"github.com/lib/pq"
	"logos.local/agent/prompts"
)

type secBatch struct {
	kind, key string
	critical  bool
	ids       []int64
}
type secClaim struct {
	id int64
	e  secMap
}
type secGroupItem struct {
	key string
	v   any
}

func secGroups(items []secGroupItem, names, shared string) []secMap {
	rows := []secMap{}
	index := map[string]secMap{}
	for _, it := range items {
		k := secJSON(it.v)
		entry := index[k]
		if entry == nil {
			entry = secMap{names: []string{}, shared: it.v}
			index[k] = entry
			rows = append(rows, entry)
		}
		entry[names] = append(entry[names].([]string), it.key)
	}
	return rows
}
func secAffected(ev secMap) []string {
	keys := map[string]bool{}
	for _, sub := range ev["subjects"].([]secMap) {
		for _, h := range sub["hosts"].([]secMap) {
			keys[secString(h["key"])] = true
		}
	}
	return sortedSet(keys)
}
func secBatchTask(checkout secMap, claims []secClaim) string {
	facts := map[string]secMap{}
	notes := map[int64]secMap{}
	items := []secMap{}
	ids := []int64{}
	for _, c := range claims {
		ev := c.e
		carriers := []secGroupItem{}
		for _, sub := range ev["subjects"].([]secMap) {
			ref := secString(sub["kind"]) + ":" + secString(sub["key"])
			for _, h := range sub["hosts"].([]secMap) {
				key := secString(h["key"])
				fields := facts[key]
				if fields == nil {
					fields = maps.Clone(h)
					delete(fields, "key")
					fields["containers"] = secMap{}
					facts[key] = fields
				}
				if sub["kind"] == "image" {
					secObj(fields["containers"])[ref] = h["containers"]
				}
			}
			carriers = append(carriers, secGroupItem{ref, sub["findings"]})
		}
		m := secPick(ev, "advisory_id", "package", "installed_version", "known_exploited", "advisory", "answers")
		m["assessment_id"] = c.id
		m["subjects"] = secGroups(carriers, "refs", "findings")
		hosts := secAffected(ev)
		m["hosts"] = hosts
		refs := []secMap{}
		for _, n := range evidenceNotes(ev) {
			id := n["id"].(int64)
			notes[id] = secPick(n, "id", "fact", "scope")
			ref := secMap{"id": id}
			if h := secStrings(n["hosts"]); !slices.Equal(h, hosts) {
				ref["hosts"] = h
			}
			refs = append(refs, ref)
		}
		m["notes"] = refs
		if n, ok := ev["omitted_notes"]; ok {
			m["omitted_notes"] = n
		}
		items = append(items, m)
		ids = append(ids, c.id)
	}
	keys := make([]string, 0, len(facts))
	for k := range facts {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	group := make([]secGroupItem, 0, len(keys))
	for _, k := range keys {
		group = append(group, secGroupItem{k, facts[k]})
	}
	listed := []secMap{}
	for _, id := range slices.Sorted(maps.Keys(notes)) {
		listed = append(listed, notes[id])
	}
	return prompts.SecurityFleet + "\nEvidence snapshot:\n" + secJSON(secMap{"checkout": checkout["repo_slug"], "checkout_kind": checkout["kind"], "assessment_ids": ids, "host_groups": secGroups(group, "hosts", "facts"), "notes": listed, "assessments": items})
}

const fleetTaskLimit = 100000

func evidenceNotes(e secMap) []secMap { notes, _ := e["notes"].([]secMap); return notes }
func shownEvidence(checkout secMap, claim secClaim) secMap {
	if len(secBatchTask(checkout, []secClaim{claim})) <= fleetTaskLimit {
		return claim.e
	}
	notes := evidenceNotes(claim.e)
	ranked := slices.Clone(notes)
	slices.SortFunc(ranked, func(a, b secMap) int {
		return cmp.Or(cmp.Compare(len(secString(a["fact"])), len(secString(b["fact"]))), cmp.Compare(a["id"].(int64), b["id"].(int64)))
	})
	keeping := func(n int) secMap {
		ids := map[int64]bool{}
		for _, p := range ranked[:n] {
			ids[p["id"].(int64)] = true
		}
		shown := []secMap{}
		for _, p := range notes {
			if ids[p["id"].(int64)] {
				shown = append(shown, p)
			}
		}
		return secMerge(claim.e, secMap{"notes": shown, "omitted_notes": len(notes) - n})
	}
	fits := func(n int) bool {
		return len(secBatchTask(checkout, []secClaim{{claim.id, keeping(n)}})) <= fleetTaskLimit
	}
	if !fits(0) {
		return nil
	}
	n := sort.Search(len(notes), func(i int) bool { return !fits(i + 1) })
	return keeping(n)
}
func criticalEvidence(evidence secMap) bool {
	for _, subject := range evidence["subjects"].([]secMap) {
		for _, finding := range subject["findings"].([]secMap) {
			if finding["severity"] == "CRITICAL" {
				return true
			}
		}
	}
	return false
}

func fleetPriority(critical bool) triggerUrgency {
	if critical {
		return triggerUrgency{value: 90, reason: "Critical fleet security assessment"}
	}
	return triggerUrgency{value: 75, reason: "Fleet security assessment"}
}

// Older sessions can cover several severities. Only change the automatic priority of waiting sessions.
func (s *secTransaction) syncFleetPriorities(rows []secMap, evidence map[secPair]secMap) {
	critical := map[int64]bool{}
	for _, r := range rows {
		if id, ok := r["session_id"].(int64); ok && r["status"] == "analyzing" {
			critical[id] = critical[id] || criticalEvidence(evidence[pairOf(r)])
		}
	}
	groups := map[bool][]int64{}
	for id, urgent := range critical {
		groups[urgent] = append(groups[urgent], id)
	}
	for _, urgent := range []bool{true, false} {
		ids := groups[urgent]
		if len(ids) == 0 {
			continue
		}
		slices.Sort(ids)
		previous, target := fleetPriority(!urgent), fleetPriority(urgent)
		s.exec(sqlSyncFleetPriority, secMap{
			"ids": pq.Array(ids), "priority": target.value, "reason": target.reason,
			"previous": previous.value, "previous_reason": previous.reason,
		})
	}
}

func (s *secTransaction) dueBatches(ceiling int) []secBatch {
	// Each queued session owns a workspace and a snapshot. Leave the remaining backlog on the pairs.
	waiting := s.one(`SELECT count(*) AS waiting FROM agent_sessions WHERE trigger_kind='security-fleet' AND status='queued'`, nil)
	if waiting == nil {
		return nil
	}
	room := ceiling - int(waiting["waiting"].(int64))
	if room <= 0 {
		return nil
	}
	var result []secBatch
	current := -1
	for _, row := range s.rows(sqlDueFleetBatches, nil) {
		kind, key := secString(row["subject_kind"]), secString(row["subject_key"])
		id := row["id"].(int64)
		critical := row["critical"] == true
		queued := row["status"] == "queued"
		if queued && current >= 0 {
			last := &result[current]
			if last.critical == critical && last.kind == kind && last.key == key && len(last.ids) < 25 {
				last.ids = append(last.ids, id)
				continue
			}
		}
		if len(result) == room {
			continue
		}
		result = append(result, secBatch{kind, key, critical, []int64{id}})
		if queued {
			current = len(result) - 1
		}
	}
	return result
}
func (s *secTransaction) queueBatch(batch secBatch) {
	rows := s.rows(sqlClaimBatch, secMap{"ids": pq.Array(batch.ids)})
	var repo secMap
	if batch.kind == "image" {
		repo = s.one(sqlFleetBatchRepo, secMap{"image": batch.key})
	}
	if repo != nil {
		repo["kind"] = "image_source"
	} else if config, _ := s.configurationRepo(); config != nil {
		repo = config
		repo["kind"] = "deployment_configuration"
	}
	checkout := repo
	claims := []secClaim{}
	shown := []secClaim{}
	evidence := s.batchEvidence(rows)
	for _, row := range rows {
		e := evidence[pairOf(row)]
		if len(e["subjects"].([]secMap)) == 0 {
			continue
		}
		c := secClaim{row["id"].(int64), e}
		fit := shownEvidence(checkout, c)
		if fit != nil {
			next := append(slices.Clone(shown), secClaim{c.id, fit})
			if len(secBatchTask(checkout, next)) > fleetTaskLimit {
				break
			}
			claims = append(claims, c)
			shown = next
			continue
		}
		const msg = "Evidence exceeds the session task limit"
		s.exec(sqlFailBatch, secMap{"ids": pq.Array([]int64{c.id}), "error": msg})
		s.event(true, c.id, "failed", securityAuthor, secMap{"error": msg})
	}
	if len(claims) == 0 {
		return
	}
	sid := s.one(sqlAllocateFleetSession, nil)["nextval"]
	name := fmt.Sprintf("security-fleet-%v", sid)
	by := "LogosOSSAgent (security)"
	work := s.one(sqlMakeFleetWorkspace, secMap{"name": name, "branch": secCO(repo["branch"], "main"), "volume": "logos_agent_ws_" + name, "by": by})
	var link any
	ref := fmt.Sprintf("security-fleet:%v:%v", claims[0].id, sid)
	if slug := secString(repo["repo_slug"]); slug != "" {
		if _, e := secSlug(slug); e != nil {
			s.err = e
			return
		}
		link = "https://github.com/" + slug + ".git"
		if repo["kind"] == "deployment_configuration" {
			ref += ":configuration"
			link = repo["repo_url"]
		}
	}
	// Claims can shrink after locking or fitting the task. Use the actual evidence we claimed.
	priority := fleetPriority(slices.ContainsFunc(claims, func(c secClaim) bool { return criticalEvidence(c.e) }))
	s.exec(sqlMakeFleetSession, secMap{
		"priority": priority.value, "reason": priority.reason,
		"session": sid, "workspace": work["id"], "task": secBatchTask(checkout, shown),
		"by": by, "kind": "security-fleet", "ref": ref, "url": link, "slug": repo["repo_slug"],
		"team_repo": repo["id"], "verification_command": repo["verification_command"],
	})
	for i, c := range claims {
		s.exec(sqlAssignFleetSession, secMap{"id": c.id, "session": sid, "fp": secFingerprint(c.e), "hosts": secJSON(secAffected(c.e))})
		detail := secMap{"session_id": sid}
		if n, ok := shown[i].e["omitted_notes"]; ok {
			detail["omitted_notes"] = n
		}
		s.event(true, c.id, "analyzing", securityAuthor, detail)
	}
}
func (a *agentAPI) queueFleet(ctx context.Context, d database) error {
	worker, err := a.store.runner(ctx)
	if err != nil || worker == nil {
		return err
	}
	state, err := a.currentControls(ctx, nil, "")
	if err != nil {
		return err
	}
	ceiling := triggerCeiling(state, worker)
	v, e := d.secDo(ctx, func(s *secTransaction) any { return s.dueBatches(ceiling) })
	if e != nil {
		return e
	}
	for _, b := range v.([]secBatch) {
		_, e = d.secDo(ctx, func(s *secTransaction) any { s.queueBatch(b); return nil })
		if e != nil {
			log.Print("Could not queue fleet assessment batch")
		}
	}
	return nil
}
func (a *agentAPI) reconcileFleet(ctx context.Context, d database) error {
	sessions, e := d.secRead(ctx, sqlCompletedFleetSessions, nil)
	if e != nil {
		return e
	}
	for _, r := range sessions {
		if slices.Contains(secActive, secString(r["session_status"])) {
			continue
		}
		if e = a.reconcileBatch(ctx, d, r); e != nil {
			log.Print("Could not reconcile fleet assessment session")
		}
	}
	return nil
}
func (a *agentAPI) reconcileBatch(ctx context.Context, d database, r secMap) error {
	sid := r["session_id"]
	q := `SELECT id,claimed_hosts FROM security_fleet_assessments WHERE session_id=:session ORDER BY id`
	if sid == nil {
		q = `SELECT id,claimed_hosts FROM security_fleet_assessments WHERE session_id IS NULL AND status='analyzing' ORDER BY id`
	}
	members, e := d.secRead(ctx, q, secMap{"session": sid})
	if e != nil {
		return e
	}
	var report map[int64]secMap
	problem := ""
	if sid == nil || r["session_status"] != "succeeded" {
		problem = secTruncate(secString(secCO(secEmptyNull(r["session_error"]), "Session ended or disappeared without a valid result")), 2000)
	} else {
		checkout := secString(r["repo_url"]) != ""
		data, err := a.securityArtifact(ctx, sid.(int64), secString(r["worker_id"]), "fleet", checkout)
		if err == nil {
			report, err = validateFleetReport(data, members, checkout)
		}
		if err != nil {
			problem = secTruncate("Invalid fleet assessment evidence: "+err.Error(), 2000)
		}
	}
	_, e = d.secDo(ctx, func(s *secTransaction) any {
		for _, member := range members {
			id := member["id"].(int64)
			status, query := "failed", sqlFailItem
			detail := secMap{"session_id": sid, "error": problem}
			params := secMap{"id": id, "session": sid, "error": problem}
			if item := report[id]; problem == "" && item != nil {
				status, query = "rated", sqlRateItem
				params["rating"] = item["rating"]
				params["report"] = secJSON(item)
				detail = secMap{"session_id": sid, "rating": item["rating"]}
			}
			if s.one(query, params) != nil {
				s.event(true, id, status, securityAuthor, detail)
			}
		}
		return nil
	})
	return e
}
