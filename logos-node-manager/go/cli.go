package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const commands = "run, deploy, wait, status, ping, self-update, self-update-status, self-update-run"

type command struct {
	name                                  string
	id, tag, requestedBy                  string
	wait, untilPulled, noLogs, json, logs bool
	timeout, maxAge                       float64
}

func parseCommand(args []string, out io.Writer) (*command, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("a command is required (%s)", commands)
	}
	c := &command{name: args[0]}
	set := flag.NewFlagSet(c.name, flag.ContinueOnError)
	set.SetOutput(out)
	switch c.name {
	case "run", "self-update-run":
	case "ping":
		set.Float64Var(&c.maxAge, "max-age", 30, "maximum heartbeat age in seconds")
	case "deploy", "self-update":
		set.StringVar(&c.id, "id", "", "unique request id")
		set.StringVar(&c.tag, "tag", "", "image tag to deploy")
		set.StringVar(&c.requestedBy, "requested-by", "", "who requested the deployment")
		if c.name == "self-update" {
			break
		}
		set.BoolVar(&c.untilPulled, "until-pulled", false, "wait for the image pull")
		set.BoolVar(&c.wait, "wait", false, "wait for completion")
		fallthrough
	case "wait":
		set.Float64Var(&c.timeout, "timeout", 2400, "seconds to wait")
		set.BoolVar(&c.noLogs, "no-logs", false, "omit the failed container's logs")
	case "status", "self-update-status":
		set.BoolVar(&c.json, "json", false, "print the whole record as JSON")
		if c.name == "status" {
			set.BoolVar(&c.logs, "logs", false, "show the failed container's logs")
		}
	default:
		return nil, fmt.Errorf("unknown command %q (choose from %s)", c.name, commands)
	}

	// The deployed workflows use both "status --json ID" and "status ID --json".
	// Parse flags until the positional argument, then continue with the rest.
	var positional []string
	for remaining := args[1:]; len(remaining) > 0; {
		if err := set.Parse(remaining); err != nil {
			return nil, err
		}
		remaining = set.Args()
		if len(remaining) > 0 {
			positional = append(positional, remaining[0])
			remaining = remaining[1:]
		}
	}
	switch c.name {
	case "status", "self-update-status", "wait", "self-update-run":
		if len(positional) == 1 {
			c.id = positional[0]
		} else if len(positional) > 0 || c.name == "wait" || c.name == "self-update-run" {
			return nil, fmt.Errorf("expected one deployment id for %s", c.name)
		}
	default:
		if len(positional) > 0 {
			return nil, fmt.Errorf("unexpected argument %q", positional[0])
		}
	}
	if c.name == "self-update" && c.id == "" {
		c.id = time.Now().UTC().Format("manual-20060102-150405")
	}
	if c.id != "" || c.name == "deploy" || c.name == "wait" || c.name == "self-update-run" {
		if err := validateID(c.id); err != nil {
			return nil, err
		}
	}
	if c.name == "deploy" || c.name == "self-update" {
		if err := validateTag(c.tag); err != nil {
			return nil, err
		}
	}
	if c.untilPulled && c.wait {
		return nil, errors.New("--wait and --until-pulled are mutually exclusive")
	}
	return c, nil
}

func heartbeatFresh(directory string, maxAge float64) bool {
	stat, err := os.Stat(filepath.Join(directory, "heartbeat"))
	return err == nil && stat.Mode().IsRegular() && max(0, time.Since(stat.ModTime()).Seconds()) <= maxAge
}

func printEvents(out io.Writer, r Record, shown int) int {
	events, _ := r["events"].([]any)
	for _, raw := range events[min(shown, len(events)):] {
		event, _ := raw.(map[string]any)
		at, _ := event["at"].(string)
		clock := at[min(len(at), 11):min(len(at), 19)]
		fmt.Fprintf(out, "[%s] %s", clock, event["phase"])
		if note, _ := event["note"].(string); note != "" {
			fmt.Fprintf(out, ": %s", note)
		}
		fmt.Fprintln(out)
	}
	return len(events)
}

func printEnding(out io.Writer, label string, r Record, logs bool) int {
	result := r.stringValue("outcome")
	if result == "" {
		result = "unfinished"
	}
	fmt.Fprintf(out, "%s %s: %s", label, r.stringValue("id"), result)
	if failure := r.stringValue("failure"); failure != "" {
		fmt.Fprintf(out, " (%s)", failure)
	}
	fmt.Fprintln(out)
	if message := r.stringValue("message"); message != "" {
		fmt.Fprintln(out, message)
	}
	if tail := r.stringValue("failure_logs"); logs && tail != "" {
		fmt.Fprintln(out, "--- end of the log of the failed container ---")
		fmt.Fprintln(out, tail)
		fmt.Fprintln(out, "--- end of the log ---")
	}
	switch result {
	case "succeeded", "unchanged":
		return 0
	case "rolled_back":
		return 10
	case "failed":
		return 11
	default:
		return 1
	}
}

func status(c *command, dir, label string, out, stderr io.Writer) int {
	var r Record
	var err error
	if c.id != "" {
		r, err = loadRecord(dir, c.id)
	} else {
		var rows []Record
		rows, err = listRecords(dir)
		if len(rows) > 0 {
			r = rows[len(rows)-1]
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
	}
	if r == nil {
		if c.id != "" {
			fmt.Fprintln(out, "there is no such", strings.ToLower(label))
			return 3
		}
		fmt.Fprintf(out, "there are no %ss yet\n", strings.ToLower(label))
		return 0
	}
	if c.json {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	fmt.Fprintf(out, "%s %s: tag %s, phase %s\n", label, r["id"], r["tag"], r["phase"])
	if path := r.stringValue("compose_file"); path != "" {
		digest := r.stringValue("compose_sha256")
		fmt.Fprintf(out, "compose file: %s (sha256 %s)\n", path, digest[:min(12, len(digest))])
	}
	printEvents(out, r, 0)
	if r["phase"] == "done" {
		printEnding(out, label, r, c.logs)
	}
	return 0
}

func followOrder(c *command, directory string, out, stderr io.Writer) int {
	start := time.Now()
	shown := 0
	var last Record
	for {
		r, err := loadRecord(directory, c.id)
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		if r != nil {
			last = r
			shown = printEvents(out, r, shown)
			switch {
			case r["phase"] == "done":
				return printEnding(out, "Deployment", r, !c.noLogs)
			case c.untilPulled && r["phase"] != "pulling" && r["phase"] != "queued":
				fmt.Fprintf(out, "The image of deployment %s is on the host. The deployment goes on there, and its result is not part of this exit code. Follow it with: node-manager wait %s; look at it later with: node-manager status %s\n", c.id, c.id, c.id)
				return 0
			}
		}
		if time.Since(start).Seconds() >= c.timeout {
			break
		}
		time.Sleep(2 * time.Second)
	}
	if last == nil {
		fmt.Fprintf(stderr, "error: there is no deployment %s\n", c.id)
		return 3
	}
	what := "finish"
	if c.untilPulled {
		what = "pull the image"
	}
	fmt.Fprintf(stderr, "error: deployment %s did not %s within %.0f s. It keeps running. Attach again with: node-manager wait %s\n", c.id, what, c.timeout, c.id)
	return 12
}

func dispatch(args []string, out, stderr io.Writer) int {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Fprintln(out, "node-manager commands:", commands)
		return 0
	}
	c, err := parseCommand(args, stderr)
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 2
	}
	root := stateDirectory()
	dir, label := filepath.Join(root, "deployments"), "Deployment"
	if strings.HasPrefix(c.name, "self-update") {
		dir, label = filepath.Join(root, "self-update"), "Self-update"
	}
	switch c.name {
	case "run":
		return runDaemon()
	case "self-update-run":
		return runSelfUpdate(c.id)
	case "ping":
		if heartbeatFresh(root, c.maxAge) {
			return 0
		}
		fmt.Fprintln(stderr, "the node manager daemon is not running")
		return 1
	case "status", "self-update-status":
		return status(c, dir, label, out, stderr)
	case "wait":
		return followOrder(c, dir, out, stderr)
	default:
		_, err := submitRecord(dir, newRecord(dir, c.id, c.tag, c.requestedBy))
		if err != nil {
			fmt.Fprintln(stderr, "error:", err)
			return 2
		}
		if !heartbeatFresh(root, 30) {
			fmt.Fprintln(stderr, "warning: the node manager daemon does not answer. The request waits until it runs.")
		}
		fmt.Fprintf(out, "%s %s is queued for tag %s\n", label, c.id, c.tag)
		if c.name == "self-update" {
			fmt.Fprintf(out, "The update starts when no deployment waits, and the manager restarts during it, so this command does not wait. Look at the result with: node-manager self-update-status %s\n", c.id)
		}
		if c.wait || c.untilPulled {
			return followOrder(c, dir, out, stderr)
		}
		return 0
	}
}

func main() { os.Exit(dispatch(os.Args[1:], os.Stdout, os.Stderr)) }
