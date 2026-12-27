// Package coding checks the two versioned SQL tasks in synthetic replays.
package coding

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	cursor       = "cursor-page-v1"
	parts        = "upload-parts-v1"
	instructions = " Beginne mit SELECT. Nutze nur die angegebene Tabelle, keine SQL-Funktionen und keine weiteren Anweisungen."
	cursorPrompt = "Aufgabe " + cursor + ". Implementiere ausschließlich die SQLite-Leseabfrage für die nächste Cursor-Seite. " +
		"Die Tabelle events(tenant_id TEXT, project_id INTEGER, created_at INTEGER, id INTEGER) enthält Events. " +
		"Beschränke die Zeilen auf :tenant und :project. Gib nur die Spalte id zurück, absteigend nach " +
		"created_at, dann id. Berücksichtige nur Schlüssel strikt nach dem bisherigen Cursor " +
		"(:time, :id) in dieser absteigenden Reihenfolge. Begrenze das Ergebnis auf :limit Zeilen. " +
		"Antworte mit genau einer SELECT-Abfrage mit den genannten benannten Parametern, ohne Erklärung." + instructions
	partsPrompt = "Aufgabe " + parts + ". Implementiere ausschließlich die SQLite-Leseabfrage für den Resume-Endpunkt. Die Tabelle " +
		"upload_parts(session_id TEXT, part_number INTEGER, byte_size INTEGER, sha256 TEXT) enthält nur " +
		"gespeicherte Parts. Gib für :session die Spalten part_number, byte_size und sha256 in dieser " +
		"Reihenfolge aus, aufsteigend nach part_number. Lücken bleiben erhalten. Liefere bei unbekannter " +
		"Session keine Zeilen. Antworte mit genau einer SELECT-Abfrage mit dem genannten benannten " +
		"Parameter, ohne Erklärung." + instructions
)

// Task matches the exact final user prompt of a reviewed synthetic task.
func Task(prompt string) string {
	switch prompt {
	case cursorPrompt:
		return cursor
	case partsPrompt:
		return parts
	}
	return ""
}

type example struct {
	rows   string
	params map[string]any
	want   [][]any
}

type fixture struct {
	table, schema string
	columns       int
	cases         [3]example
}

var tasks = map[string]fixture{
	cursor: {
		table:   "events",
		schema:  "CREATE TABLE events(tenant_id TEXT, project_id INTEGER, created_at INTEGER, id INTEGER)",
		columns: 1,
		cases: [3]example{
			{
				"('a',1,12,8), ('a',1,12,6), ('a',1,11,9), ('a',1,12,4), ('a',1,10,7)",
				map[string]any{"tenant": "a", "project": 1, "time": 12, "id": 8, "limit": 2}, [][]any{{6}, {4}},
			},
			{
				"('b',9,3,5), ('a',9,3,7), ('a',8,3,9), ('a',9,2,8)",
				map[string]any{"tenant": "a", "project": 9, "time": 4, "id": 1, "limit": 6}, [][]any{{7}, {8}},
			},
			{
				"('b',1,5,2), ('b',1,6,1)",
				map[string]any{"tenant": "b", "project": 1, "time": 5, "id": 2, "limit": 3}, nil,
			},
		},
	},
	parts: {
		table:   "upload_parts",
		schema:  "CREATE TABLE upload_parts(session_id TEXT, part_number INTEGER, byte_size INTEGER, sha256 TEXT)",
		columns: 3,
		cases: [3]example{
			{
				"('a',7,12,'ab'), ('a',2,24,'cd'), ('b',1,6,'ef')",
				map[string]any{"session": "a"}, [][]any{{2, 24, "cd"}, {7, 12, "ab"}},
			},
			{
				"('c',1,0,'aa'), ('b',1,20,'bc'), ('b',6,0,'de')",
				map[string]any{"session": "b"}, [][]any{{1, 20, "bc"}, {6, 0, "de"}},
			},
			{"('a',1,1,'00')", map[string]any{"session": "missing"}, nil},
		},
	},
}

// ValidTask reports whether a recorded task has a known set of cases.
func ValidTask(task string) bool {
	_, ok := tasks[task]
	return ok
}

var fence = regexp.MustCompile("(?is)^```(?:sql|sqlite)?[ \\t]*\\r?\\n(.+?)\\r?\\n```$")
var selectQuery = regexp.MustCompile("(?i)^SELECT\\b")

// Check returns only the ordered outcomes. The visible answer and its results
// stay in memory and are discarded after evaluation.
func Check(task, visible string) []bool {
	f, ok := tasks[task]
	result := make([]bool, len(f.cases))
	if !ok || len(visible) > 4096*utf8.UTFMax || !utf8.ValidString(visible) || utf8.RuneCountInString(visible) > 4096 || strings.IndexByte(visible, 0) >= 0 {
		return result
	}
	statement := strings.TrimSpace(visible)
	if match := fence.FindStringSubmatch(statement); match != nil {
		statement = strings.TrimSpace(match[1])
	}
	if len(statement) > 4096 || !selectQuery.MatchString(statement) {
		return result
	}
	for i, tc := range f.cases {
		result[i] = passes(f, tc, statement)
	}
	return result
}
