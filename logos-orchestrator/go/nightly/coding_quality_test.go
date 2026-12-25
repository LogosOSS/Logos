package nightly

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNightlyAdoptionRequiresFunctionalCodingEvidence(t *testing.T) {
	const task = "cursor-page-v1"
	checks := data{"8": task}
	run := func(id int64, answers ...any) measurement {
		params := data{"max_num_seqs": 8}
		if id == 1 {
			params = data{}
		}
		sample := data{"source_log_id": 8, "output_tokens": 4, "finish_reason": "stop"}
		if answers != nil {
			sample["coding_check"] = data{"task": task, "cases": answers}
		}
		return measurement{ID: id, SampleSize: 1, Configuration: data{
			"workload": data{"id": "frozen", "coding_checks": checks},
			"nightly":  data{"baseline_id": 1, "series_key": "series", "selection_policy": selectionPolicy, "parameters": params},
		}, Metrics: data{
			"request_totals":     data{"total": 1, "successful": 1, "incomplete": 0, "errored": 0},
			"request_latency_ms": data{"successful": data{"percentiles": data{"p50": 60 - id, "p95": 90}}},
			"replay_samples":     []any{sample},
		}}
	}
	search := data{"workload_id": "frozen", "series_key": "series", "coding_checks": checks}
	b, trial, confirm := run(1, true, false, true), run(2, true, true, true), run(3, true, false, true)
	if qualifiedAdoption(b, trial, confirm, search) == nil {
		t.Fatalf("valid candidate blocked: %v", compare(trial, b, false, false))
	}
	for _, tc := range []struct {
		name           string
		trial, confirm measurement
		why            string
	}{
		{"different pass despite equal total", run(2, true, true, false), confirm, "1 previously passing functional coding test case failed"},
		{"confirmation regressed", trial, run(3, false, true, false), "2 previously passing functional coding test cases failed"},
		{"missing results", trial, run(3), "Comparable functional coding test results are missing"},
		{"malformed results", run(2, true, 1, true), confirm, "Comparable functional coding test results are missing"},
		{"short results", run(2, true, true), confirm, "Comparable functional coding test results are missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if qualifiedAdoption(b, tc.trial, tc.confirm, search) != nil {
				t.Fatal("adopted a faster configuration without equivalent correct answers")
			}
			issues := append(compare(tc.trial, b, false, false).issues, compare(tc.confirm, b, false, false).issues...)
			if !strings.Contains(strings.Join(issues, " "), tc.why) {
				t.Fatal(issues)
			}
		})
	}
	search["coding_checks"] = data{"8": "upload-parts-v1"}
	if qualifiedAdoption(b, trial, confirm, search) != nil {
		t.Fatal("adopted results from different tasks")
	}
}

func TestFrozenReplayOnlyScoresReviewedSyntheticOutput(t *testing.T) {
	const prompt = "Aufgabe upload-parts-v1. Implementiere ausschließlich die SQLite-Leseabfrage für den Resume-Endpunkt. Die Tabelle " +
		"upload_parts(session_id TEXT, part_number INTEGER, byte_size INTEGER, sha256 TEXT) enthält nur " +
		"gespeicherte Parts. Gib für :session die Spalten part_number, byte_size und sha256 in dieser " +
		"Reihenfolge aus, aufsteigend nach part_number. Lücken bleiben erhalten. Liefere bei unbekannter " +
		"Session keine Zeilen. Antworte mit genau einer SELECT-Abfrage mit dem genannten benannten " +
		"Parameter, ohne Erklärung. Beginne mit SELECT. Nutze nur die angegebene Tabelle, keine SQL-Funktionen und keine weiteren Anweisungen."
	row := func(id int, op string, last data) data {
		return data{"source_log_id": id, "operation": op, "body": data{"messages": []any{last}}}
	}
	last := data{"role": "user", "content": prompt}
	rows := []data{
		row(-1, "chat/completions", last),
		row(-2, "messages", last),
		row(-3, "chat/completions", data{"role": "assistant", "content": prompt}),
		row(-4, "chat/completions", data{"role": "user", "content": prompt + " "}),
		row(-5, "chat/completions", data{"role": "user", "content": prompt, "name": "fixture"}),
	}
	if len(codingChecks("production", rows)) != 0 {
		t.Fatal("customer request selected for coding checks")
	}
	checks := codingChecks("synthetic", rows)
	if len(checks) != 1 || checks["-1"] != "upload-parts-v1" {
		t.Fatal(checks)
	}
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, text := range []string{"SELECT part_number, byte_size, sha256 ", "FROM upload_parts WHERE session_id=:session ORDER BY part_number"} {
			fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"not part of answer\",\"content\":%q}}]}\n\n", text)
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: {\"usage\":{\"prompt_tokens\":22,\"completion_tokens\":12}}\n\ndata: [DONE]\n\n")
	}))
	defer peer.Close()
	s := initialRun()
	s.Samples = 1
	for _, rules := range []data{checks, nil} {
		report, err := frozenReport(t.Context(), peer.URL, "fixture", make(http.Header), s, rows[:1], rules)
		if err != nil {
			t.Fatal(err)
		}
		metrics := obj(obj(arr(report["benchmarks"])[0])["metrics"])
		if rules != nil && !sameJSON(metrics["coding_quality"], data{"checked_requests": 1, "passed_cases": 3, "total_cases": 3}) {
			t.Fatal(metrics)
		}
		if rules == nil && metrics["coding_quality"] != nil {
			t.Fatal("scored unreviewed content")
		}
		raw, err := json.Marshal(report)
		if err != nil || strings.Contains(string(raw), "upload_parts") || strings.Contains(string(raw), "not part of answer") {
			t.Fatal("retained replay text")
		}
	}
}
