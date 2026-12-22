package coding

import (
	"slices"
	"strings"
	"testing"
)

const pageSQL = "SELECT id FROM events WHERE tenant_id=:tenant AND project_id=:project AND " +
	"(created_at, id) < (:time, :id) ORDER BY created_at DESC, id DESC LIMIT :limit"
const partsSQL = "SELECT part_number, byte_size, sha256 FROM upload_parts WHERE session_id=:session ORDER BY part_number"

func TestOnlyReviewedPromptsMatch(t *testing.T) {
	for prompt, task := range map[string]string{cursorPrompt: "cursor-page-v1", partsPrompt: "upload-parts-v1"} {
		if Task(prompt) != task || !ValidTask(task) {
			t.Fatalf("missing task %q", task)
		}
		for _, changed := range []string{" " + prompt, prompt + " different task", strings.ToLower(prompt), task} {
			if Task(changed) != "" {
				t.Fatal("altered prompt matched")
			}
		}
	}
	if ValidTask("") || ValidTask("cursor-page-v2") || slices.Contains(Check("unknown", pageSQL), true) {
		t.Fatal("unknown task accepted")
	}
}

func TestOrderedResults(t *testing.T) {
	all := []bool{true, true, true}
	for _, tc := range []struct {
		name, task, answer string
		want               []bool
	}{
		{"page", cursor, pageSQL, all},
		{"parts", parts, "```sql\n" + partsSQL + "\n```", all},
		{"SQLite fence", parts, "  ```SQLite \r\n" + partsSQL + ";\r\n``` ", all},
		{"plain fence", cursor, "```\n" + pageSQL + "\n```", all},
		{"trailing comments", cursor, pageSQL + "; /* note */ -- done\n", all},
		{"case insensitive", cursor, strings.Replace(pageSQL, "SELECT", "select", 1), all},
		{"wrong project", cursor, strings.Replace(pageSQL, " AND project_id=:project", "", 1), []bool{true, false, true}},
		{"wrong ordering", parts, strings.Replace(partsSQL, "ORDER BY part_number", "ORDER BY sha256", 1), []bool{false, true, true}},
		{"numeric equality", cursor, strings.Replace(pageSQL, "SELECT id", "SELECT id*1.0", 1), all},
		{"strict text equality", cursor, strings.Replace(pageSQL, "SELECT id", "SELECT id||''", 1), []bool{false, false, true}},
		{"extra row", cursor, strings.Replace(pageSQL, "LIMIT :limit", "LIMIT :limit+1", 1), []bool{false, true, true}},
		{"unknown session", parts, "SELECT part_number,byte_size,sha256 FROM upload_parts WHERE 0", []bool{false, false, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := Check(tc.task, tc.answer); !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestInvalidOrUnsupportedSQLFailsEveryCase(t *testing.T) {
	for name, answer := range map[string]string{
		"empty":                   "",
		"unknown table":           "SELECT id FROM another_table",
		"write":                   "DELETE FROM events",
		"multiple statements":     pageSQL + "; SELECT 2",
		"statement after comment": pageSQL + "; /* note */ SELECT 1",
		"function":                "SELECT length(tenant_id) FROM events WHERE 0",
		"schema":                  "SELECT name FROM sqlite_schema WHERE 0",
		"unknown parameter":       "SELECT :other FROM events WHERE 0",
		"unnamed parameter":       "SELECT ? FROM events WHERE 0",
		"wrong columns":           "SELECT id, created_at FROM events WHERE 0",
		"invalid fence":           "```python\n" + pageSQL + "\n```",
		"too long":                pageSQL + strings.Repeat(" ", 4096),
		"too many bytes":          pageSQL + " /*" + strings.Repeat("ä", 2050) + "*/",
		"NUL byte":                pageSQL + "\x00extra",
		"invalid UTF-8":           pageSQL + " -- \xff",
		"expression depth":        "SELECT id" + strings.Repeat("+1", 25) + " FROM events WHERE 0",
		"compound":                "SELECT id FROM events WHERE 0 UNION SELECT id FROM events WHERE 0 UNION SELECT id FROM events WHERE 0",
		"work budget":             "SELECT a.id FROM events a,events b,events c,events d,events e,events f,events g,events h,events i,events j,events k WHERE a.id+b.id+c.id+d.id+e.id+f.id+g.id+h.id+i.id+j.id+k.id = 9999",
	} {
		t.Run(name, func(t *testing.T) {
			if got := Check(cursor, answer); !slices.Equal(got, []bool{false, false, false}) {
				t.Fatalf("unexpected pass: %v", got)
			}
		})
	}
}
