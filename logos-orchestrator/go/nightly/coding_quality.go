package nightly

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"logos.local/orchestrator/nightly/coding"
)

// Only exact, reviewed synthetic prompts opt into functional scoring.
func codingChecks(provenance string, rows []data) data {
	if provenance != "synthetic" {
		return nil
	}
	var checks data
	for _, row := range rows {
		if op, present := row["operation"]; present && op != "chat/completions" {
			continue
		}
		messages := arr(sub(row, "body", "messages"))
		id, ok := whole(row["source_log_id"])
		if !ok || len(messages) == 0 {
			continue
		}
		last := obj(messages[len(messages)-1])
		if len(last) != 2 || last["role"] != "user" {
			continue
		}
		if task := coding.Task(str(last["content"])); task != "" {
			if checks == nil {
				checks = data{}
			}
			checks[strconv.FormatInt(id, 10)] = task
		}
	}
	return checks
}

// Capture only visible text from the first choice for a reviewed task.
// Exceeding the size limit invalidates the answer instead of scoring a prefix.
type codingAnswer struct {
	visible  strings.Builder
	overflow bool
}

func (a *codingAnswer) add(delta string) {
	if a == nil || a.overflow {
		return
	}
	if len(delta) > 4096*utf8.UTFMax-a.visible.Len() {
		a.overflow = true
		a.visible.Reset()
		return
	}
	a.visible.WriteString(delta)
}

func scoreAnswers(metrics data, checks data, samples []replaySample, details []data) {
	if len(checks) == 0 {
		return
	}
	passed, total := 0, 0
	for i, sample := range samples {
		task := str(checks[strconv.FormatInt(sample.ID, 10)])
		if task == "" {
			continue
		}
		results := coding.Check(task, sample.answer)
		details[i]["coding_check"] = data{"task": task, "cases": results}
		total += len(results)
		for _, ok := range results {
			if ok {
				passed++
			}
		}
	}
	metrics["coding_quality"] = data{"checked_requests": len(checks), "passed_cases": passed, "total_cases": total}
}

// Compare the individual cases. A new success on one input cannot make up
// for a wrong answer to an input the baseline handled correctly.
func codingIssue(m, b measurement, baseline []measuredSample, candidate map[any]measuredSample) string {
	const missing = "Comparable functional coding test results are missing"
	required := sub(b.Configuration, "workload", "coding_checks")
	if !sameJSON(required, sub(m.Configuration, "workload", "coding_checks")) {
		return missing
	}
	checks := obj(required)
	if required != nil && checks == nil {
		return missing
	}
	regressions, seen := 0, 0
	for _, before := range baseline {
		after := candidate[before.id]
		expected, configured := checks[fmt.Sprint(before.id)]
		if !configured && !before.hasCheck && !after.hasCheck {
			continue
		}
		task := str(expected)
		if !coding.ValidTask(task) || before.check["task"] != task || after.check["task"] != task {
			return missing
		}
		prev, now := arr(before.check["cases"]), arr(after.check["cases"])
		if len(prev) != 3 || len(now) != len(prev) {
			return missing
		}
		for i, raw := range prev {
			good, ok := raw.(bool)
			stillGood, valid := now[i].(bool)
			if !ok || !valid {
				return missing
			}
			if good && !stillGood {
				regressions++
			}
		}
		seen++
	}
	if seen != len(checks) {
		return missing
	}
	if regressions == 0 {
		return ""
	}
	noun := "cases"
	if regressions == 1 {
		noun = "case"
	}
	return fmt.Sprintf("%d previously passing functional coding test %s failed", regressions, noun)
}
