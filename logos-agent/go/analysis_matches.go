package main

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

type analysisRow = map[string]any

func asRows(value any) []analysisRow {
	items, _ := value.([]any)
	rows := make([]analysisRow, len(items))
	for i, item := range items {
		rows[i], _ = item.(map[string]any)
	}
	return rows
}
func rowText(row analysisRow, key string) string {
	v := row[key]
	if v == nil {
		return ""
	}
	if value, ok := v.(string); ok {
		return value
	}
	return fmt.Sprint(v)
}
func textValue(value string) *string {
	s := strings.TrimSpace(value)
	if s == "" {
		return nil
	}
	return &s
}
func rowInt(v any) *int64 {
	if v == nil {
		return nil
	}
	if n, ok := intArg(v); ok {
		return &n
	}
	switch n := v.(type) {
	case float64:
		if math.IsInf(n, 0) || math.IsNaN(n) || n >= math.MaxInt64 || n < math.MinInt64 {
			return nil
		}
		i := int64(n)
		return &i
	case json.Number:
		f, err := n.Float64()
		if err == nil {
			return rowInt(f)
		}
	}
	return nil
}

var objKeys = []string{"latency", "quality", "price"}

func priorityList(raw any, slo string) []string {
	if stored, ok := raw.(string); ok {
		var decoded any
		if json.Unmarshal([]byte(stored), &decoded) == nil {
			raw = decoded
		}
	}
	list, _ := raw.([]any)
	var order []string
	for _, item := range list {
		key := strings.ToLower(strings.TrimSpace(fmt.Sprint(item)))
		if slices.Contains(objKeys, key) && !slices.Contains(order, key) {
			order = append(order, key)
		}
	}
	if len(order) == 0 {
		switch slo {
		case "ux-critical":
			return slices.Clone(objKeys)
		case "ux-background":
			return []string{"price", "quality", "latency"}
		default:
			return []string{"quality", "latency", "price"}
		}
	}
	for _, key := range objKeys {
		if !slices.Contains(order, key) {
			order = append(order, key)
		}
	}
	return order
}
func workflowName(row analysisRow, i int) string {
	if name := strings.TrimSpace(rowText(row, "name")); name != "" {
		return name
	}
	return fmt.Sprintf("workflow-%d", i+1)
}

var workflowSeparator = regexp.MustCompile(`[^0-9a-z]+`)

func workflowKey(name string) string {
	return strings.TrimSpace(workflowSeparator.ReplaceAllString(strings.ToLower(strings.ReplaceAll(name, "ß", "ss")), " "))
}

type fileSet map[string]bool

func addWorkflowFile(index map[string]fileSet, name, path string) {
	name = workflowKey(name)
	if path == "" {
		return
	}
	if index[name] == nil {
		index[name] = fileSet{}
	}
	index[name][path] = true
}

type highest struct {
	score, index int
	tie          bool
}

func (b highest) consider(i, score int) highest {
	if score > b.score {
		return highest{score: score, index: i}
	}
	if score == b.score {
		b.tie = true
	}
	return b
}
func matchWorkflows(prev, prevRecs, fresh, rawRecs []analysisRow) map[int]analysisRow {
	matched := map[int]analysisRow{}
	used := map[int]bool{}
	first := map[string]int{}
	priorFiles := map[string]fileSet{}
	newFiles := map[string]fileSet{}
	for i, row := range prev {
		k := workflowKey(rowText(row, "name"))
		if _, ok := first[k]; !ok && k != "" {
			first[k] = i
		}
	}
	for _, r := range prevRecs {
		if name := rowText(r, "workflow_name"); name != "" {
			addWorkflowFile(priorFiles, name, rowText(r, "file_path"))
		}
	}
	for _, r := range rawRecs {
		if r != nil {
			addWorkflowFile(newFiles, cmp.Or(rowText(r, "workflow"), rowText(r, "workflow_name")), strings.TrimSpace(rowText(r, "file_path")))
		}
	}
	for i, row := range fresh {
		if row == nil {
			continue
		}
		name := workflowName(row, i)
		if j, ok := first[workflowKey(name)]; ok && !used[j] {
			matched[i] = prev[j]
			used[j] = true
		}
		for _, r := range asRows(row["recommendations"]) {
			if r != nil {
				addWorkflowFile(newFiles, name, strings.TrimSpace(rowText(r, "file_path")))
			}
		}
	}
	// Recompute the highest overlap after each set of mutually unique pairs.
	for {
		oldBest := map[int]highest{}
		newBest := map[int]highest{}
		for j, old := range prev {
			if used[j] {
				continue
			}
			files := priorFiles[workflowKey(rowText(old, "name"))]
			for i, row := range fresh {
				if row == nil || matched[i] != nil {
					continue
				}
				other := newFiles[workflowKey(workflowName(row, i))]
				score := 0
				for file := range files {
					if other[file] {
						score++
					}
				}
				if score > 0 {
					oldBest[j] = oldBest[j].consider(i, score)
					newBest[i] = newBest[i].consider(j, score)
				}
			}
		}
		count := 0
		for j, best := range oldBest {
			other := newBest[best.index]
			if !best.tie && !other.tie && other.index == j {
				matched[best.index] = prev[j]
				used[j] = true
				count++
			}
		}
		if count == 0 {
			return matched
		}
	}
}
func normalizedDiagram(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRightFunc(line, unicode.IsSpace)
	}
	return strings.Join(lines, "\n")
}
func diagramFor(proposed string, prev analysisRow) (string, bool, *string, *string) {
	if prev["diagram_set_by_owner"] != true {
		return proposed, false, nil, nil
	}
	owner := rowText(prev, "diagram_mermaid")
	dismissed := textValue(rowText(prev, "dismissed_diagram_mermaid"))
	diagram := normalizedDiagram(proposed)
	if diagram == "" || diagram == normalizedDiagram(owner) || dismissed != nil && diagram == normalizedDiagram(*dismissed) {
		return owner, true, nil, dismissed
	}
	return owner, true, &proposed, dismissed
}

type fileGroup struct{ file, workflow string }

func matchSites(previous, current []analysisRow) map[int]analysisRow {
	type indices struct{ current, previous []int }
	groups := map[fileGroup]*indices{}
	for i, row := range current {
		key := fileGroup{rowText(row, "file_path"), rowText(row, "workflow_name")}
		if groups[key] == nil {
			groups[key] = &indices{}
		}
		groups[key].current = append(groups[key].current, i)
	}
	for i, row := range previous {
		key := fileGroup{rowText(row, "file_path"), rowText(row, "workflow_name")}
		if g := groups[key]; g != nil {
			g.previous = append(g.previous, i)
		}
	}
	matched := map[int]analysisRow{}
	used := map[int]bool{}
	type pair struct {
		gap        uint64
		fresh, old int
	}
	for _, g := range groups {
		if len(g.previous) > 0 && len(g.current) > 10000/len(g.previous) {
			continue
		}
		pairs := make([]pair, 0, len(g.current)*len(g.previous))
		for _, i := range g.current {
			for _, j := range g.previous {
				a, b := rowInt(current[i]["start_line"]), rowInt(previous[j]["start_line"])
				gap := uint64(0)
				if a != nil && b != nil {
					hi, lo := max(*a, *b), min(*a, *b)
					gap = uint64(hi) - uint64(lo)
				}
				pairs = append(pairs, pair{gap, i, j})
			}
		}
		slices.SortFunc(pairs, func(a, b pair) int {
			return cmp.Or(cmp.Compare(a.gap, b.gap), cmp.Compare(a.fresh, b.fresh), cmp.Compare(a.old, b.old))
		})
		for _, p := range pairs {
			if matched[p.fresh] == nil && !used[p.old] {
				matched[p.fresh] = previous[p.old]
				used[p.old] = true
			}
		}
	}
	files := map[string]*indices{}
	for i, r := range current {
		if matched[i] == nil {
			k := rowText(r, "file_path")
			if files[k] == nil {
				files[k] = &indices{}
			}
			files[k].current = append(files[k].current, i)
		}
	}
	for j, r := range previous {
		if !used[j] {
			if g := files[rowText(r, "file_path")]; g != nil {
				g.previous = append(g.previous, j)
			}
		}
	}
	for _, ids := range files {
		if len(ids.current) == 1 && len(ids.previous) == 1 {
			matched[ids.current[0]] = previous[ids.previous[0]]
		}
	}
	return matched
}

type reviewDecision struct {
	status                       string
	slo, priority, key, by, when any
}

func carriedReview(previous analysisRow, slo string, order []string) reviewDecision {
	pending := reviewDecision{status: "pending"}
	status := rowText(previous, "review_status")
	recommended := rowText(previous, "recommended_slo")
	switch status {
	case "accepted", "overridden":
		confirmed := cmp.Or(rowText(previous, "confirmed_slo"), recommended)
		raw := previous["confirmed_objective_priority"]
		if raw == nil {
			raw = previous["objective_priority"]
		}
		expected := priorityList(raw, confirmed)
		if confirmed == slo && slices.Equal(order, expected) {
			encoded, _ := json.Marshal(expected)
			return reviewDecision{status, confirmed, string(encoded), previous["api_key_id"], previous["reviewed_by"], previous["reviewed_at"]}
		}
	case "rejected":
		if recommended == slo && slices.Equal(order, priorityList(previous["objective_priority"], slo)) {
			return reviewDecision{status: status, by: previous["reviewed_by"], when: previous["reviewed_at"]}
		}
	}
	return pending
}
func parseConfidence(v any) float64 {
	if n, e := strconv.ParseFloat(fmt.Sprint(v), 64); e == nil {
		return n
	}
	return .5
}
