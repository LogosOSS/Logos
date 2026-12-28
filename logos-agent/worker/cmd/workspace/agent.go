package main

import (
	"bufio"
	"cmp"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

//go:embed environment.txt
var defaultNotes string

const continuePrompt = "Your connection to the model was interrupted — the platform froze this session to give a waiting user its capacity, and the answer you were receiving was cut off. Nothing you had already done was lost: the working copy is exactly as you left it. Carry on from where you were. If you are unsure how far you got, check `git status` and the files you were editing before assuming anything."

func prompt(task string) string {
	var pictures []string
	for _, p := range strings.Split(os.Getenv("LOGOS_SESSION_IMAGES"), ",") {
		if strings.TrimSpace(p) != "" {
			pictures = append(pictures, "  "+p)
		}
	}
	if len(pictures) > 0 {
		task += "\n\nThe request came with images. They have been downloaded for you and you can open them with the Read tool:\n" + strings.Join(pictures, "\n") + "\nLook at them before you decide anything — on a visual report they are usually the whole description.\n"
	}
	if notes, ok := os.LookupEnv("LOGOS_SESSION_ENVIRONMENT_NOTES"); ok {
		if n := strings.TrimSpace(notes); n != "" {
			return task + "\n\n" + n + "\n"
		}
		return task + "\n"
	}
	return task + "\n\n" + defaultNotes
}
func hasConversation() bool {
	found := false
	_ = filepath.WalkDir(filepath.Join(home(), ".claude", "projects"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && strings.HasSuffix(p, ".jsonl") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}
func pauses() int {
	b, _ := os.ReadFile(filepath.Join(setting("LOGOS_STATE_DIR", "/logos/state"), "interruptions"))
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
func cmdTimeout(text string) bool {
	s := strings.ToLower(strings.TrimSpace(text))
	return strings.HasPrefix(s, "request timed out. if the api is slow to answer,") && strings.Contains(s, "api_timeout_ms")
}
func interrupted(s string) bool {
	s = strings.ToLower(s)
	for _, v := range []string{"connection lost mid-response", "connection error", "api error: request timed out", "the response stopped arriving", "response above may be incomplete", "fetch failed", "socket hang up", "econnreset"} {
		if strings.Contains(s, v) {
			return true
		}
	}
	return false
}
func singleLine(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 140 {
		return string(r[:139]) + "…"
	}
	return string(r)
}
func toolDetail(name string, args document) string {
	short := func(s string) string { return singleLine(strings.TrimPrefix(strings.TrimSpace(s), checkout+"/")) }
	switch name {
	case "Bash":
		return singleLine(text(args["command"]))
	case "Read", "NotebookEdit":
		p := short(cmp.Or(text(args["file_path"]), text(args["notebook_path"])))
		if n, ok := args["offset"].(float64); ok && p != "" {
			return fmt.Sprintf("%s:%d", p, int(n))
		}
		return p
	case "Edit", "Write":
		return short(text(args["file_path"]))
	case "Grep":
		p := singleLine(text(args["pattern"]))
		if path := short(text(args["path"])); path != "" {
			return p + " in " + path
		}
		return p
	case "Glob":
		return singleLine(text(args["pattern"]))
	case "WebFetch", "WebSearch":
		return singleLine(cmp.Or(text(args["url"]), text(args["query"])))
	case "Task":
		return singleLine(cmp.Or(text(args["description"]), text(args["subagent_type"])))
	case "TodoWrite":
		if t, ok := args["todos"].([]any); ok {
			s := fmt.Sprintf("%d steps", len(t))
			for _, item := range t {
				obj := object(item)
				if obj["status"] == "in_progress" && text(obj["content"]) != "" {
					s += ", on '" + text(obj["content"]) + "'"
					break
				}
			}
			return singleLine(s)
		}
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if s := strings.TrimSpace(text(args[k])); s != "" {
			return singleLine(s)
		}
	}
	return ""
}

type usage struct {
	in, out int
	cost    float64
}

func totals(e document) usage {
	u := object(e["usage"])
	return usage{int(number(u["input_tokens"]) + number(u["cache_creation_input_tokens"])), int(number(u["output_tokens"])), number(e["total_cost_usd"])}
}
func (u usage) print() {
	fmt.Printf("[usage] in=%d", u.in)
	if u.out != 0 {
		fmt.Printf(" out=%d", u.out)
	}
	fmt.Println()
}
func render(e document, spent *usage) bool {
	switch e["type"] {
	case "system":
		if e["subtype"] == "init" {
			fmt.Println("[agent] model=" + redact(text(e["model"])))
		}
	case "assistant":
		msg := object(e["message"])
		timeout := false
		for _, v := range array(msg["content"]) {
			block := object(v)
			switch block["type"] {
			case "text":
				s := strings.TrimSpace(text(block["text"]))
				if s != "" {
					fmt.Println(redact(s))
					timeout = timeout || (text(e["parent_tool_use_id"]) == "" && cmdTimeout(s))
				}
			case "tool_use":
				name := cmp.Or(text(block["name"]), "tool")
				s := "[tool] " + name
				if d := toolDetail(name, object(block["input"])); d != "" {
					s += ": " + d
				}
				fmt.Println(redact(s))
			}
		}
		u := totals(msg)
		if u.in != 0 || u.out != 0 {
			spent.in += u.in
			spent.out += u.out
			spent.print()
		}
		return timeout
	case "result":
		fmt.Println("[result] " + text(e["subtype"]))
		u := totals(e)
		spent.in = max(spent.in, u.in)
		spent.out = max(spent.out, u.out)
		spent.print()
	}
	return false
}

type invocation struct {
	code                        int
	usage                       usage
	result, interrupted, frozen bool
}

func drive(task string, resuming bool, a *activity, spent *usage, reminderFile string) (invocation, error) {
	out := invocation{}
	before := pauses()
	hook := document{"type": "command", "command": "/usr/local/bin/logos-agent-workspace activity", "timeout": 3}
	defs := []any{document{"hooks": []any{hook}}}
	settings, _ := json.Marshal(document{"hooks": document{"PostToolUse": defs, "PostToolUseFailure": defs}})
	args := []string{"-p", task, "--output-format", "stream-json", "--verbose", "--permission-mode", "bypassPermissions", "--settings", string(settings)}
	if resuming {
		args = append(args, "--continue")
	}
	if v := strings.TrimSpace(os.Getenv("LOGOS_SESSION_MAX_TURNS")); digits.MatchString(v) {
		args = append(args, "--max-turns", v)
	}
	cmd := exec.Command("/opt/logos-workspace-tools/node_modules/.bin/claude", args...)
	cmd.Env = append(os.Environ(), "LOGOS_ACTIVITY_REMINDER_FILE="+reminderFile)
	cmd.Dir = checkout
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return out, err
	}
	cmd.Stderr = cmd.Stdout
	if err = cmd.Start(); err != nil {
		return out, err
	}
	rd := bufio.NewReader(pipe)
	root := ""
	for {
		raw, readErr := rd.ReadString('\n')
		line := strings.TrimSuffix(raw, "\n")
		if line != "" {
			out.interrupted = out.interrupted || interrupted(line)
			var data any
			if json.Unmarshal([]byte(line), &data) != nil {
				fmt.Println(redact(line))
				out.interrupted = out.interrupted || cmdTimeout(line)
			} else if e := object(data); e != nil {
				if root == "" && e["type"] == "system" && e["subtype"] == "init" && text(e["parent_tool_use_id"]) == "" {
					root = text(e["session_id"])
				}
				a.observe(e, root)
				timeout := render(e, spent)
				out.interrupted = out.interrupted || timeout
				if e["type"] == "result" {
					out.result = true
					out.usage = totals(e)
				}
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return out, readErr
		}
	}
	if err = cmd.Wait(); err != nil {
		var status *exec.ExitError
		if !errors.As(err, &status) {
			return out, err
		}
		out.code = status.ExitCode()
	}
	out.frozen = pauses() > before
	out.interrupted = out.interrupted || out.frozen
	return out, nil
}
func runAgent(r document) error {
	task, err := required("LOGOS_SESSION_TASK")
	if err != nil {
		return err
	}
	if _, err = required("LOGOS_SESSION_BRANCH"); err != nil {
		return err
	}
	if os.Getenv("ANTHROPIC_BASE_URL") == "" {
		return errors.New("no model endpoint provided; the agent has no model to call")
	}
	p := prompt(task)
	carry := flagOn("LOGOS_SESSION_CONTINUE") && hasConversation()
	if carry {
		p = "This is the same piece of work you have been doing in this checkout, one round later. Everything you did before is still here, and so is your reasoning for it — do not start over and do not re-read what you already know. Here is what came back:\n\n" + p
	}
	reminderPath := ""
	if f, err := os.CreateTemp("", "logos-progress-reminder-*"); err == nil {
		defer os.Remove(f.Name())
		if f.Close() == nil {
			reminderPath = f.Name()
		}
	}
	logf("starting agent")
	started := time.Now()
	a := newActivity()
	spent, total := usage{}, usage{}
	pauses, unexplained := 0, 0
	for n := 0; ; n++ {
		if n > 0 {
			logf("the agent's connection was cut; continuing where it left off (attempt %d)", n+1)
			p = continuePrompt
		}
		run, err := drive(p, n > 0 || carry, a, &spent, reminderPath)
		if err != nil {
			return err
		}
		if !run.result {
			run.usage.in = max(run.usage.in, spent.in-total.in)
			run.usage.out = max(run.usage.out, spent.out-total.out)
		}
		total.in += run.usage.in
		total.out += run.usage.out
		total.cost += run.usage.cost
		if run.code == 0 {
			r["tokens_in"], r["tokens_out"], r["cost_usd"] = total.in, total.out, total.cost
			logf("agent finished in %.0fs with exit code 0", time.Since(started).Seconds())
			return nil
		}
		if !run.interrupted {
			return fmt.Errorf("agent exited with code %d", run.code)
		}
		if run.frozen {
			pauses++
			if pauses > 60 {
				return fmt.Errorf("the session was cut off %d times (pauses) and could not be continued", pauses)
			}
		} else {
			unexplained++
			if unexplained > 3 {
				return fmt.Errorf("the session was cut off %d times (unexplained interruptions) and could not be continued", unexplained)
			}
		}
	}
}
