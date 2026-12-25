package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type labels []string

func (l *labels) String() string     { return strings.Join(*l, ",") }
func (l *labels) Set(s string) error { *l = append(*l, s); return nil }
func requestArgs(args []string) (document, time.Duration, error) {
	options := flag.NewFlagSet("logos-github", flag.ContinueOnError)
	timeout := options.Float64("timeout", 180, "Seconds to wait for the worker reply")
	if err := options.Parse(args); err != nil {
		return nil, 0, err
	}
	args = options.Args()
	if len(args) == 0 {
		return nil, 0, errors.New("expected issue, issues or comment")
	}
	req := document{"action": args[0]}
	switch args[0] {
	case "issues":
		opts := flag.NewFlagSet("issues", flag.ContinueOnError)
		var tags labels
		opts.Var(&tags, "label", "Filter by label")
		assignee := opts.String("assignee", "", "Filter by assignee")
		state := opts.String("state", "open", "open, closed or all")
		page := opts.Int("page", 1, "Page number")
		if err := opts.Parse(args[1:]); err != nil {
			return nil, 0, err
		}
		if opts.NArg() != 0 || (*state != "open" && *state != "closed" && *state != "all") {
			return nil, 0, errors.New("invalid issues options")
		}
		req["state"], req["page"] = *state, *page
		if len(tags) > 0 {
			req["labels"] = tags
		}
		if *assignee != "" {
			req["assignee"] = *assignee
		}
	case "issue", "comment":
		nargs := 2
		if args[0] == "comment" {
			nargs = 3
		}
		if len(args) != nargs {
			return nil, 0, errors.New("invalid issue arguments")
		}
		n, err := strconv.Atoi(args[1])
		if err != nil {
			return nil, 0, err
		}
		req["number"] = n
		if args[0] == "comment" {
			body := args[2]
			if body == "-" {
				b, err := io.ReadAll(os.Stdin)
				if err != nil {
					return nil, 0, err
				}
				body = string(b)
			}
			if body == "" {
				return nil, 0, errors.New("a comment needs a body")
			}
			req["body"] = body
		}
	default:
		return nil, 0, errors.New("unknown command")
	}
	return req, time.Duration(*timeout * float64(time.Second)), nil
}
func githubRequest(args []string) int {
	req, timeout, err := requestArgs(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	buf := make([]byte, 16)
	if _, err = rand.Read(buf); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	buf[6] = buf[6]&15 | 64
	buf[8] = buf[8]&63 | 128
	name := hex.EncodeToString(buf) + ".json"
	if err = atomicJSON(filepath.Join(artifacts(), "github-requests"), name, req, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	answer := filepath.Join(setting("LOGOS_STATE_DIR", "/logos/state"), "github", name)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if data, err := os.ReadFile(answer); err == nil {
			var reply document
			if json.Unmarshal(data, &reply) == nil {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				_ = enc.Encode(reply)
				if reply["ok"] == true {
					return 0
				}
				return 1
			}
			time.Sleep(500 * time.Millisecond)
			continue
		}
		time.Sleep(time.Second)
	}
	_ = json.NewEncoder(os.Stdout).Encode(document{"ok": false, "error": "the runner did not answer in time; the request may still be carried out"})
	return 2
}
