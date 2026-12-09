// Command workspace runs one phase of a Logos agent session inside its assigned container.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const checkout = "/workspace/repo"
const memory = "/workspace/.memory"

type document map[string]any

func setting(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}
func required(key string) (string, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return "", fmt.Errorf("%s is not set", key)
	}
	return v, nil
}
func flagOn(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}
func artifacts() string               { return setting("LOGOS_ARTIFACT_DIR", "/artifacts") }
func home() string                    { return setting("HOME", "/workspace/.home") }
func logf(format string, args ...any) { fmt.Printf("[session] "+format+"\n", args...) }
func text(v any) string               { s, _ := v.(string); return s }
func object(v any) document           { s, _ := v.(map[string]any); return s }
func array(v any) []any               { s, _ := v.([]any); return s }
func number(v any) float64            { n, _ := v.(float64); return n }
func atomicJSON(dir, name string, value any, durable bool) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".logos-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	enc.SetEscapeHTML(false)
	err = enc.Encode(value)
	if err == nil && durable {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
func readRegular(path string, max int64) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	s, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !s.Mode().IsRegular() || s.Size() > max {
		return nil, errors.New("invalid session artifact")
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if int64(len(b)) > max {
		return nil, errors.New("session artifact exceeds its size limit")
	}
	return b, err
}
func restoreUsage(r document) {
	b, err := readRegular(filepath.Join(artifacts(), "result.json"), 1<<20)
	if err != nil {
		return
	}
	var saved document
	if json.Unmarshal(b, &saved) != nil {
		return
	}
	for _, k := range []string{"tokens_in", "tokens_out", "cost_usd"} {
		if n, ok := saved[k].(float64); ok {
			r[k] = n
		}
	}
}
func runPhase(r document) error {
	phase := strings.ToLower(strings.TrimSpace(setting("LOGOS_SESSION_PHASE", "agent")))
	switch phase {
	case "ssh-trust":
		repo, err := required("LOGOS_REPO_URL")
		if err != nil {
			return err
		}
		f, err := os.OpenFile("/logos/ssh_known_hosts", os.O_RDWR, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			return err
		}
		_, err = command("/tmp", true, "git", "ls-remote", "--", repo, "HEAD")
		return err
	case "prepare":
		return prepare(r)
	case "snapshot":
		return snapshot(r)
	case "finalize":
		return finalize(r)
	default:
		return runAgent(r)
	}
}
func main() {
	if filepath.Base(os.Args[0]) == "logos-github" {
		os.Exit(githubRequest(os.Args[1:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "activity" {
		activityHook()
		return
	}
	r := document{"branch": os.Getenv("LOGOS_SESSION_BRANCH"), "pr_url": nil, "committed": false, "files_changed": 0, "tokens_in": 0, "tokens_out": 0, "cost_usd": 0, "error": nil}
	err := runPhase(r)
	if err != nil {
		msg := redact(err.Error())
		fmt.Fprintln(os.Stderr, "[session] ERROR:", msg)
		r["error"] = msg
	}
	if writeErr := atomicJSON(artifacts(), "result.json", r, true); writeErr != nil {
		fmt.Fprintln(os.Stderr, "[session] could not persist the phase result:", writeErr)
		os.Exit(1)
	}
	if err != nil {
		os.Exit(1)
	}
	logf("phase complete")
}
