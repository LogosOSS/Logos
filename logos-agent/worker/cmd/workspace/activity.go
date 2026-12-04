package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

var progressLine = regexp.MustCompile("^Logos progress: (100|[1-9]?[0-9])%$")
var digits = regexp.MustCompile("^[0-9]+$")
var uriCredential = regexp.MustCompile(`(://[^/\s:@]+:)[^@/\s]+@`)
var headerCredential = regexp.MustCompile(`(?i)(\bauthorization\s*:\s*(?:bearer|basic)\s+)[A-Za-z0-9+/=._~-]+`)
var bearerCredential = regexp.MustCompile(`(?i)(\bbearer\s+)[A-Za-z0-9+/=._~-]{16,}`)
var tokenCredential = regexp.MustCompile(`\b(?:gh[pousr]_|github_pat_|sk-(?:ant-)?)[A-Za-z0-9_-]{16,}`)

func redact(s string) string {
	for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if v := os.Getenv(k); v != "" {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	for _, k := range []string{"HTTPS_PROXY", "https_proxy"} {
		if u, e := url.Parse(os.Getenv(k)); e == nil && u.User != nil {
			if p, ok := u.User.Password(); ok && p != "" {
				s = strings.ReplaceAll(s, p, "***")
			}
		}
	}
	s = uriCredential.ReplaceAllString(s, "${1}***@")
	s = headerCredential.ReplaceAllString(s, "${1}***")
	s = bearerCredential.ReplaceAllString(s, "${1}***")
	return tokenCredential.ReplaceAllString(s, "***")
}
func activeSeconds() (int64, bool) {
	raw, err := os.ReadFile(filepath.Join(setting("LOGOS_STATE_DIR", "/logos/state"), "active-origin"))
	if err != nil {
		return 0, false
	}
	start, err := strconv.ParseFloat(strings.TrimSpace(string(raw)), 64)
	if err != nil {
		return 0, false
	}
	return max(0, int64(float64(time.Now().UnixMicro())/1e6-start)), true
}

const reminder = "Briefly estimate overall completion of the current Logos task. Include a standalone line 'Logos progress: N%' (integer 0–100) in your next assistant response, then continue working."

func activityHook() {
	var event document
	if json.NewDecoder(os.Stdin).Decode(&event) != nil {
		return
	}
	kind := text(event["hook_event_name"])
	if text(event["agent_id"]) != "" || text(event["agent_type"]) != "" || (kind != "PostToolUse" && kind != "PostToolUseFailure") {
		return
	}
	active, ok := activeSeconds()
	if !ok || active < 600 {
		return
	}
	if !reminderDue(os.Getenv("LOGOS_ACTIVITY_REMINDER_FILE"), active) {
		return
	}
	_ = json.NewEncoder(os.Stdout).Encode(document{"hookSpecificOutput": document{"hookEventName": kind, "additionalContext": reminder}})
}

func reminderDue(path string, active int64) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	f, err := os.OpenFile(path, os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Getuid()) || stat.Nlink != 1 {
		return false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX) != nil {
		return false
	}
	b, err := io.ReadAll(io.LimitReader(f, 100))
	if err != nil {
		return false
	}
	last := int64(0)
	if len(b) > 0 {
		last, err = strconv.ParseInt(string(b), 10, 64)
		if err != nil {
			return false
		}
	}
	if active-last < 600 {
		return false
	}
	if err = f.Truncate(0); err != nil {
		return false
	}
	if _, err = f.WriteAt([]byte(strconv.FormatInt(active, 10)), 0); err != nil {
		return false
	}
	return true

}
func hash(s string) string { b := sha256.Sum256([]byte(s)); return hex.EncodeToString(b[:]) }

// Persisted message IDs use the ASCII escaping and separators of Python's json.dumps.
func jsonWord(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			out.WriteByte('\\')
			out.WriteRune(r)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\t':
			out.WriteString(`\t`)
		case '\r':
			out.WriteString(`\r`)
		default:
			if r >= 32 && r < 127 {
				out.WriteRune(r)
			} else {
				for _, c := range utf16.Encode([]rune{r}) {
					fmt.Fprintf(&out, "\\u%04x", c)
				}
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}

type messageRow struct {
	ID        string `json:"id"`
	Actor     string `json:"actor"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}
type activity struct {
	starts                   map[string]string
	calls, children, reports map[string]bool
	data                     document
	rows                     []messageRow
	seen                     []string
	omitted                  int
}

func newActivity() *activity {
	return &activity{starts: map[string]string{}, calls: map[string]bool{}, children: map[string]bool{}, reports: map[string]bool{}, data: document{}}
}
func (a *activity) recordChild(key string) {
	child := a.starts[key]
	if a.calls[key] && child != "" && !a.children[child] {
		a.children[child] = true
		a.data["subagent_count"] = len(a.children)
		_ = atomicJSON(artifacts(), "activity.json", a.data, false)
	}
}
func (a *activity) observe(event document, root string) {
	if root == "" || text(event["session_id"]) != root || event["isReplay"] == true {
		return
	}
	kind := text(event["type"])
	if kind == "system" && event["subtype"] == "task_started" && event["task_type"] == "local_agent" {
		child, call := text(event["task_id"]), text(event["tool_use_id"])
		if child != "" && call != "" {
			key := root + "/" + call
			a.starts[key] = child
			a.recordChild(key)
		}
	}
	if kind != "assistant" {
		return
	}
	msg := object(event["message"])
	parent, has := event["parent_tool_use_id"]
	id := text(msg["id"])
	blocks := array(msg["content"])
	if has && (parent == nil || text(parent) != "") && event["isMeta"] != true && event["isApiErrorMessage"] != true && msg["role"] == "assistant" && id != "" && msg["model"] != "<synthetic>" {
		actor := "main"
		who := text(event["agent_id"])
		if who == "" {
			who = a.starts[root+"/"+text(parent)]
		}
		if who == "" {
			who = text(parent)
		}
		if who != "" {
			actor = "child-" + hash(who)[:8]
		}
		var parts []string
		for _, v := range blocks {
			b := object(v)
			if b["type"] == "text" {
				if s, ok := b["text"].(string); ok {
					parts = append(parts, s)
				}
			}
		}
		content := strings.Join(parts, "\n\n")
		if strings.TrimSpace(content) != "" {
			a.message(root, actor, id, text(event["uuid"]), redact(content))
		}
	}
	for _, v := range blocks {
		block := object(v)
		if block["type"] == "tool_use" && (block["name"] == "Agent" || block["name"] == "Task" || block["name"] == "SendMessage") && text(block["id"]) != "" {
			key := root + "/" + text(block["id"])
			a.calls[key] = true
			a.recordChild(key)
		}
	}
	if !has || parent != nil || text(event["agent_id"]) != "" || id == "" || a.reports[id] {
		return
	}
	for _, v := range blocks {
		b := object(v)
		if b["type"] != "text" {
			continue
		}
		for _, line := range strings.Split(text(b["text"]), "\n") {
			match := progressLine.FindStringSubmatch(strings.TrimSpace(line))
			if match == nil {
				continue
			}
			a.reports[id] = true
			if elapsed, ok := activeSeconds(); ok {
				n, _ := strconv.Atoi(match[1])
				a.data["progress_percent"], a.data["progress_active_s"], a.data["progress_reported_us"] = n, elapsed, time.Now().UnixMicro()
				_ = atomicJSON(artifacts(), "activity.json", a.data, false)
			}
			return
		}
	}
}
func (a *activity) message(root, actor, id, uuid, content string) {
	key := hash("[" + jsonWord(root) + ", " + jsonWord(actor) + ", " + jsonWord(id) + "]")[:32]
	if uuid == "" {
		uuid = hash(content)
	}
	envelope := hash(key + "/" + uuid)
	for _, v := range a.seen {
		if v == envelope {
			return
		}
	}
	a.seen = append(a.seen, envelope)
	if len(a.seen) > 512 {
		a.seen = a.seen[1:]
	}
	i := 0
	for i < len(a.rows) && a.rows[i].ID != key {
		i++
	}
	if i == len(a.rows) {
		a.rows = append(a.rows, messageRow{ID: key, Actor: actor})
	}
	r := &a.rows[i]
	if r.Truncated {
		return
	}
	if r.Text != "" {
		content = r.Text + "\n\n" + content
	}
	chars := []rune(content)
	r.Truncated = len(chars) > 16384
	r.Text = string(chars[:min(len(chars), 16384)])
	total := 0
	for _, row := range a.rows {
		total += len([]rune(row.Text))
	}
	for len(a.rows) > 64 || total > 65536 {
		total -= len([]rune(a.rows[0].Text))
		a.rows = a.rows[1:]
		a.omitted++
	}
	_ = atomicJSON(artifacts(), "messages.json", document{"messages": a.rows, "omitted": a.omitted}, false)
}
