package main

import (
	"context"
	"database/sql"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// A workflow step tag is at most this long.
	maxTagLength = 80
	// A stored step name is at most this long.
	maxStepNameLength = 200
)

var (
	tagSeparators    = regexp.MustCompile(`[\s_]+`)
	tagForbidden     = regexp.MustCompile(`[^a-z0-9-]`)
	tagRepeatedDash  = regexp.MustCompile(`-{2,}`)
	mermaidNodeIDExp = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
)

// stepRef is a stored workflow step as a later analysis finds it: its tag and the SLO its team confirmed.
type stepRef struct {
	id       int64
	tag, slo *string
}

// stepContext carries what the steps of one import share. The tags of a team are unique across its
// repositories, so they are allocated only under the team lock.
type stepContext struct {
	team int64
	// taken holds every tag of the team that is not free; reserved the tags of the steps this analysis replaces,
	// which only their own successors may claim again.
	taken, reserved map[string]bool
	// own holds the steps of this analysis before a re-ingest replaced them, keyed by workflow key and name.
	own map[string]stepRef
	// previous holds the steps of the matched previous workflows, by workflow ID and step name.
	previous map[int64]map[string]stepRef
	// keys names the workflow of each new workflow ID; previousWorkflow maps it to its matched predecessor.
	keys             map[int64]string
	previousWorkflow map[int64]int64
}

func newStepContext(team int64) *stepContext {
	return &stepContext{
		team: team, taken: map[string]bool{}, reserved: map[string]bool{}, own: map[string]stepRef{},
		previous: map[int64]map[string]stepRef{}, keys: map[int64]string{}, previousWorkflow: map[int64]int64{},
	}
}

func ownStepKey(workflowKey, name string) string { return workflowKey + "\x00" + name }

// normalizeWorkflowTag is a lowercase kebab-case tag of [a-z0-9-] with at most 80 characters, or "" when
// nothing is left.
func normalizeWorkflowTag(raw string) string {
	tag := tagSeparators.ReplaceAllString(strings.ToLower(raw), "-")
	tag = tagForbidden.ReplaceAllString(tag, "")
	tag = strings.Trim(tagRepeatedDash.ReplaceAllString(tag, "-"), "-")
	if len(tag) > maxTagLength {
		tag = tag[:maxTagLength]
	}
	return strings.TrimRight(tag, "-")
}

// uniqueWorkflowTag is the tag, else tag-2, tag-3, ... (the first not taken), and reserves it in taken.
func uniqueWorkflowTag(tag string, taken map[string]bool) string {
	candidate := tag
	for number := 2; taken[candidate]; number++ {
		suffix := "-" + strconv.Itoa(number)
		base := tag
		if len(base) > maxTagLength-len(suffix) {
			base = base[:maxTagLength-len(suffix)]
		}
		candidate = strings.TrimRight(base, "-") + suffix
	}
	taken[candidate] = true
	return candidate
}

// uniqueStepName is the name, else "name (2)", "name (3)", ... (the first not used), and reserves it in used.
func uniqueStepName(name string, used map[string]bool) string {
	candidate := name
	for number := 2; used[candidate]; number++ {
		suffix := " (" + strconv.Itoa(number) + ")"
		base := []rune(name)
		if len(base) > maxStepNameLength-len(suffix) {
			base = base[:maxStepNameLength-len(suffix)]
		}
		candidate = strings.TrimRight(string(base), " \t\r\n") + suffix
	}
	used[candidate] = true
	return candidate
}

// stepName is a trimmed step name cut to maxStepNameLength characters, or "" when blank.
func stepName(value any) string {
	name := strings.TrimSpace(textOf(value))
	if utf8.RuneCountInString(name) > maxStepNameLength {
		name = string([]rune(name)[:maxStepNameLength])
	}
	return strings.TrimRight(name, " \t\r\n")
}

// mermaidNodeID is a Mermaid node id: letters, digits and underscores only, or "".
func mermaidNodeID(value any) string {
	node := strings.TrimSpace(textOf(value))
	if mermaidNodeIDExp.MatchString(node) {
		return node
	}
	return ""
}

func textOf(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	return ""
}

// callOrder sorts the LLM calls of one workflow: by line (calls without one last), then by file.
func callOrder(a, b analysisRow) bool {
	la, lb := rowInt(a["start_line"]), rowInt(b["start_line"])
	switch {
	case (la == nil) != (lb == nil):
		return lb == nil
	case la != nil && *la != *lb:
		return *la < *lb
	}
	return rowText(a, "file_path") < rowText(b, "file_path")
}

// seedSLO is the confirmed SLO a carried review hands to its step; a pending review hands none.
func seedSLO(review reviewDecision) *string {
	if review.status != "accepted" && review.status != "overridden" {
		return nil
	}
	if slo, ok := review.slo.(string); ok && slo != "" {
		return &slo
	}
	return nil
}

func nullable(value *string) any {
	if value == nil {
		return nil
	}
	return *value
}

// lockTeamTags serializes tag allocation for a team until the transaction ends, so two imports of one team
// (even for different repositories) cannot pick the same free tag, and returns every tag its steps hold.
func lockTeamTags(ctx context.Context, tx *sql.Tx, team int64) (map[string]bool, error) {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtext('ai-workflow-tags'), $1)`, team); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT tag FROM ai_workflow_steps WHERE team_id=$1 AND tag IS NOT NULL`, team)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tags := map[string]bool{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		tags[tag] = true
	}
	return tags, rows.Err()
}

// ownSteps are the steps of an analysis about to be replaced, keyed by workflow key and step name, and all their
// tags. A name that occurs twice in one workflow is left out of the map, as for the previous analysis; its tag is
// still returned so that it stays reserved.
func ownSteps(ctx context.Context, tx *sql.Tx, analysis int64) (map[string]stepRef, map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT w.name,s.name,s.tag,s.confirmed_slo FROM ai_workflow_steps s
 JOIN ai_workflows w ON w.id=s.workflow_id WHERE w.analysis_id=$1 ORDER BY s.sort_order,s.id`, analysis)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	steps, duplicated, tags := map[string]stepRef{}, map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var workflow, name string
		var tag, slo sql.NullString
		if err := rows.Scan(&workflow, &name, &tag, &slo); err != nil {
			return nil, nil, err
		}
		key := ownStepKey(workflowKey(workflow), name)
		if _, seen := steps[key]; seen {
			duplicated[key] = true
		}
		ref := stepRef{}
		if tag.Valid {
			ref.tag = &tag.String
			tags[tag.String] = true
		}
		if slo.Valid {
			ref.slo = &slo.String
		}
		steps[key] = ref
	}
	for key := range duplicated {
		delete(steps, key)
	}
	return steps, tags, rows.Err()
}

// previousSteps are the steps of the matched previous workflows, by workflow ID and step name. A name that occurs
// twice in one workflow is left out.
func previousSteps(ctx context.Context, tx *sql.Tx, workflows []int64) (map[int64]map[string]stepRef, error) {
	result := map[int64]map[string]stepRef{}
	if len(workflows) == 0 {
		return result, nil
	}
	ids := make([]string, len(workflows))
	for i, id := range workflows {
		ids[i] = strconv.FormatInt(id, 10)
	}
	rows, err := tx.QueryContext(ctx, `SELECT s.id,s.workflow_id,s.name,s.tag,s.confirmed_slo FROM ai_workflow_steps s
 WHERE s.workflow_id=ANY(string_to_array($1,',')::bigint[]) ORDER BY s.sort_order,s.id`, strings.Join(ids, ","))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	duplicated := map[int64]map[string]bool{}
	for rows.Next() {
		var id, workflow int64
		var name string
		var tag, slo sql.NullString
		if err := rows.Scan(&id, &workflow, &name, &tag, &slo); err != nil {
			return nil, err
		}
		if result[workflow] == nil {
			result[workflow] = map[string]stepRef{}
		}
		if _, seen := result[workflow][name]; seen {
			if duplicated[workflow] == nil {
				duplicated[workflow] = map[string]bool{}
			}
			duplicated[workflow][name] = true
		}
		ref := stepRef{id: id}
		if tag.Valid {
			ref.tag = &tag.String
		}
		if slo.Valid {
			ref.slo = &slo.String
		}
		result[workflow][name] = ref
	}
	for workflow, names := range duplicated {
		for name := range names {
			delete(result[workflow], name)
		}
	}
	return result, rows.Err()
}

type stepPlan struct {
	name, recommended string
	previous, own     *stepRef
	node              string
	seed              *string
}

// insertWorkflowSteps inserts the steps of one workflow and returns step name -> step ID. A step keeps the confirmed
// SLO and tag of its own earlier version after a re-ingest, else of the same-named step of the matched previous
// workflow (whose tag is released first). A step with neither takes the SLO of its carried review and a fresh tag.
func insertWorkflowSteps(ctx context.Context, tx *sql.Tx, sc *stepContext, workflow int64, steps []stepPlan) (map[string]int64, error) {
	ids := map[string]int64{}
	for order, step := range steps {
		var confirmed, tag *string
		switch {
		case step.own != nil && step.own.tag != nil && sc.reserved[*step.own.tag]:
			confirmed, tag = step.own.slo, step.own.tag
			delete(sc.reserved, *tag)
		case step.previous != nil:
			confirmed, tag = step.previous.slo, step.previous.tag
			if tag != nil {
				if _, err := tx.ExecContext(ctx, `UPDATE ai_workflow_steps SET tag=NULL WHERE id=$1 AND team_id=$2`, step.previous.id, sc.team); err != nil {
					return nil, err
				}
				sc.taken[*tag] = true
			}
		}
		if confirmed == nil && step.own == nil && step.previous == nil {
			confirmed = step.seed
		}
		if tag == nil {
			base := normalizeWorkflowTag(step.name)
			if base == "" {
				base = "step"
			}
			fresh := uniqueWorkflowTag(base, sc.taken)
			tag = &fresh
		}
		var id int64
		err := tx.QueryRowContext(ctx, `INSERT INTO ai_workflow_steps(workflow_id,team_id,name,sort_order,tag,recommended_slo,confirmed_slo,node_id)
 VALUES($1,$2,$3,$4,$5,$6,$7,nullif($8,'')) RETURNING id`, workflow, sc.team, step.name, order, *tag, step.recommended, nullable(confirmed), step.node).Scan(&id)
		if err != nil {
			return nil, err
		}
		ids[step.name] = id
	}
	return ids, nil
}

// insertSteps creates one step per LLM call of each workflow and returns site index -> step ID. A call names its
// step in "step" or "step_name", else it is "Step <n>" (numbered among the unnamed calls of its workflow).
// Duplicate names become "name (2)", "name (3)", ... Calls outside every workflow get no step.
func insertSteps(ctx context.Context, tx *sql.Tx, sc *stepContext, sites []analysisRow, workflowIDs []*int64, slos []string, reviews []reviewDecision) (map[int]int64, error) {
	perWorkflow := map[int64][]int{}
	var order []int64
	for i, workflow := range workflowIDs {
		if workflow == nil {
			continue
		}
		if _, seen := perWorkflow[*workflow]; !seen {
			order = append(order, *workflow)
		}
		perWorkflow[*workflow] = append(perWorkflow[*workflow], i)
	}
	stepIDs := map[int]int64{}
	for _, workflow := range order {
		indexes := perWorkflow[workflow]
		sort.SliceStable(indexes, func(a, b int) bool { return callOrder(sites[indexes[a]], sites[indexes[b]]) })
		named := map[int]string{}
		position := 0
		for _, i := range indexes {
			name := stepName(sites[i]["step"])
			if name == "" {
				name = stepName(sites[i]["step_name"])
			}
			if name == "" {
				position++
				name = "Step " + strconv.Itoa(position)
			}
			named[i] = name
		}
		used := map[string]bool{}
		names := map[int]string{}
		plans := make([]stepPlan, 0, len(indexes))
		previous := sc.previous[sc.previousWorkflow[workflow]]
		for _, i := range indexes {
			name := uniqueStepName(named[i], used)
			names[i] = name
			plan := stepPlan{name: name, recommended: slos[i], node: mermaidNode(sites[i]), seed: seedSLO(reviews[i])}
			if ref, ok := previous[name]; ok {
				plan.previous = &ref
			}
			key := ownStepKey(sc.keys[workflow], name)
			if ref, ok := sc.own[key]; ok {
				plan.own = &ref
				delete(sc.own, key)
			}
			plans = append(plans, plan)
		}
		ids, err := insertWorkflowSteps(ctx, tx, sc, workflow, plans)
		if err != nil {
			return nil, err
		}
		for i, name := range names {
			stepIDs[i] = ids[name]
		}
	}
	return stepIDs, nil
}

func mermaidNode(site analysisRow) string {
	if node := mermaidNodeID(site["node"]); node != "" {
		return node
	}
	return mermaidNodeID(site["node_id"])
}
