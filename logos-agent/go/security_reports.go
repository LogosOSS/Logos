package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

var secSHA = secPattern(`^[0-9a-f]{40,64}$`, 40, 64)

func secRelative(v any) (any, error) {
	s, e := secText(1, 500)(v)
	path := secString(s)
	if e != nil || strings.HasPrefix(path, "/") || slices.Contains(strings.Split(path, "/"), "..") {
		return nil, fmt.Errorf("Evidence must name a repository-relative path")
	}
	return s, nil
}

var secArtifactEvidence = secObject(false, reqField("path", secRelative), reqField("finding", secText(20, 4000)))
var secIncidentArtifact = secObject(true, reqField("outcome", secText(1, 24, "not_affected", "awaiting_upstream", "fix_available", "action_required")), reqField("commit_sha", secSHA), reqField("rationale", secText(40, 8000)), reqField("evidence", secArray(secArtifactEvidence, 1, 30)), reqField("recommended_action", secText(20, 6000)), reqField("action", secText(1, 24, "none", "upgrade", "mitigate", "disable_component", "shutdown_system")), optField("affected_components", secArray(secText(0, 1<<30), 0, 30), []any{}), optField("patched_version", secText(0, 200), nil), optField("patch_source", secText(0, 2000), nil), optField("upstream_repositories", secArray(secSlug, 0, 10), []any{}))
var secHostList = secArray(secText(0, 1<<30), 0, 2000)
var secQuestion = secObject(true, reqField("question", secText(20, 2000)), reqField("hosts", secArray(secText(0, 1<<30), 1, 2000)))
var secFleetItem = secObject(true, reqField("assessment_id", secID), reqField("rating", secText(1, 20, secRatings...)), reqField("rationale", secText(40, 8000)), reqField("recommended_action", secText(20, 6000)), reqField("affected_hosts", secHostList), optField("questions", secArray(secQuestion, 0, 20), []any{}), optField("commit_sha", secSHA, nil))
var secFleetArtifact = secObject(true, reqField("items", secArray(secFleetItem, 1, 25)))

func (a *agentAPI) securityArtifact(ctx context.Context, sid int64, worker, kind string, checkout bool) (secMap, error) {
	var result secMap
	if worker != "" {
		reply, e := a.commands.call(ctx, worker, "assessment", secMap{"session_id": sid, "kind": kind, "checkout": checkout})
		if e != nil {
			return nil, e
		}
		if reply.status != 200 {
			return nil, fmt.Errorf("worker evidence unavailable (HTTP %d)", reply.status)
		}
		dec := json.NewDecoder(bytes.NewReader(reply.data))
		dec.UseNumber()
		if e := dec.Decode(&result); e != nil {
			return nil, e
		}
		if msg, ok := result["error"]; ok {
			return nil, fmt.Errorf("%v", msg)
		}
	} else {
		file, limit := "security-assessment.json", int64(128000)
		if kind == "fleet" {
			file = "fleet-assessment.json"
			limit = 256000
		}
		raw, e := readArtifact(sid, nil, file, limit)
		if e != nil {
			return nil, e
		}
		var document secMap
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if e = dec.Decode(&document); e != nil {
			return nil, e
		}
		result = secMap{"document": document, "checkout_sha": nil}
		if checkout {
			raw, e = readArtifactAt(setting("LOGOS_AGENT_STATE_ROOT", "/var/lib/logos-agent/state"), sid, nil, "checkout_baseline.json", 64*1024)
			if e != nil {
				return nil, e
			}
			var proof struct {
				SHA string `json:"checkout_sha"`
			}
			if e = json.Unmarshal(raw, &proof); e != nil {
				return nil, e
			}
			result["checkout_sha"] = proof.SHA
		}
	}
	if checkout && secString(result["checkout_sha"]) == "" {
		return nil, fmt.Errorf("Missing trusted checkout commit")
	}
	return result, nil
}
func validateIncidentReport(e secMap) (secMap, error) {
	value, err := secIncidentArtifact(e["document"])
	if err != nil {
		return nil, err
	}
	r := secObj(value)
	out := r["outcome"]
	action := r["action"]
	affected := secList(r["affected_components"])
	if r["commit_sha"] != e["checkout_sha"] {
		return nil, fmt.Errorf("Assessment does not describe the trusted checkout commit")
	}
	if p := secString(r["patch_source"]); p != "" {
		if _, err = secURL(p); err != nil {
			return nil, err
		}
	}
	if out == "fix_available" && (secString(r["patched_version"]) == "" || secString(r["patch_source"]) == "") {
		return nil, fmt.Errorf("A fix needs a released patched version and its authoritative source")
	}
	if out == "not_affected" && (action != "none" || len(affected) > 0) {
		return nil, fmt.Errorf("Not affected must not carry affected components or mitigation actions")
	}
	if out != "not_affected" && len(affected) == 0 {
		return nil, fmt.Errorf("Name the affected components")
	}
	if (action == "disable_component" || action == "shutdown_system") && out != "action_required" {
		return nil, fmt.Errorf("Service interruption recommendations require operator action")
	}
	return r, nil
}
func validateFleetReport(e secMap, members []secMap, checkout bool) (map[int64]secMap, error) {
	value, err := secFleetArtifact(e["document"])
	if err != nil {
		return nil, err
	}
	items := map[int64]secMap{}
	allowed := map[int64][]string{}
	for _, r := range members {
		allowed[r["id"].(int64)] = secStrings(r["claimed_hosts"])
	}
	for _, item := range secDocs(secObj(value)["items"]) {
		id := item["assessment_id"].(int64)
		hosts, ok := allowed[id]
		if !ok || items[id] != nil {
			return nil, fmt.Errorf("fleet items must be exactly the batch's assessments")
		}
		qs := secDocs(item["questions"])
		if (item["rating"] == "unconfirmed") != (len(qs) > 0) {
			return nil, fmt.Errorf("only an unconfirmed rating asks questions")
		}
		named := secStrings(item["affected_hosts"])
		for _, q := range qs {
			named = append(named, secStrings(q["hosts"])...)
		}
		for _, h := range named {
			if !slices.Contains(hosts, h) {
				return nil, fmt.Errorf("fleet assessment %d names hosts outside its evidence", id)
			}
		}
		if checkout && item["commit_sha"] != e["checkout_sha"] {
			return nil, fmt.Errorf("Fleet assessment does not describe the trusted checkout commit")
		}
		delete(item, "assessment_id")
		items[id] = item
	}
	if len(items) != len(allowed) {
		return nil, fmt.Errorf("fleet items must be exactly the batch's assessments")
	}
	return items, nil
}
