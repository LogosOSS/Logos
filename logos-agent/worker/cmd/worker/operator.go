package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type operatorCommand struct {
	ID, Operation string
	Args          json.RawMessage `json:"arguments"`
}
type operatorArgs struct {
	ID         int64 `json:"session_id"`
	Name, Kind string
	Checkout   bool
	Workspaces []storageRequest
}

// Pin each directory descriptor and compare its inode before accepting a child. The final
// entry must be a regular file even when the sandbox edits its artifacts concurrently.
func artifact(dir, rel string, limit int64) ([]byte, error) {
	if limit < 0 || !filepath.IsLocal(rel) {
		return nil, errors.New("invalid artifact path or limit")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("artifact owner directory is not a directory")
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	roots := []*os.Root{r}
	defer func() {
		for _, d := range roots {
			_ = d.Close()
		}
	}()
	current, err := r.Stat(".")
	if err != nil || !os.SameFile(info, current) {
		return nil, errors.New("artifact directory changed")
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for _, part := range parts[:len(parts)-1] {
		info, err = r.Lstat(part)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("artifact directory must not be a link")
		}
		next, err := r.OpenRoot(part)
		if err != nil {
			return nil, err
		}
		roots = append(roots, next)
		current, err = next.Stat(".")
		if err != nil || !os.SameFile(info, current) {
			return nil, errors.New("artifact directory changed")
		}
		r = next
	}
	name := parts[len(parts)-1]
	expected, err := r.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !expected.Mode().IsRegular() || expected.Size() > limit {
		return nil, errors.New("invalid or oversized artifact")
	}
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil || !os.SameFile(expected, actual) || actual.Size() > limit {
		return nil, errors.New("artifact changed while opening")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, errors.New("artifact grew beyond its limit")
	}
	return b, nil
}
func (w *worker) evidence(args operatorArgs, dir string) ([]byte, error) {
	name, limit := "", int64(0)
	switch args.Kind {
	case "incident":
		name, limit = "security-assessment.json", 128000
	case "fleet":
		name, limit = "fleet-assessment.json", 256000
	default:
		return nil, errors.New("unknown assessment kind")
	}
	b, err := artifact(dir, name, limit)
	if err != nil || !json.Valid(b) {
		return nil, errors.New("invalid assessment document")
	}
	var sha any
	if args.Checkout {
		proof, err := artifact(filepath.Join(w.cfg.state, strconv.FormatInt(args.ID, 10)), "checkout_baseline.json", 64*1024)
		if err != nil {
			return nil, err
		}
		var baseline struct {
			SHA string `json:"checkout_sha"`
		}
		if json.Unmarshal(proof, &baseline) != nil || baseline.SHA == "" {
			return nil, errors.New("missing trusted checkout")
		}
		sha = baseline.SHA
	}
	return json.Marshal(record{"document": json.RawMessage(b), "checkout_sha": sha})
}
func (w *worker) execute(ctx context.Context, cmd operatorCommand) ([]byte, error) {
	var args operatorArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		return nil, err
	}
	if cmd.Operation == "storage" {
		return w.engine.storage(ctx, w.cfg.artifacts, args.Workspaces)
	}
	if args.ID <= 0 {
		return nil, errors.New("invalid session ID")
	}
	dir := filepath.Join(w.cfg.artifacts, strconv.FormatInt(args.ID, 10))
	switch cmd.Operation {
	case "messages":
		return artifact(dir, "messages.json", 512*1024)
	case "screenshot":
		if args.Name == "" || strings.HasPrefix(args.Name, ".") || strings.ContainsAny(args.Name, "/\\") {
			return nil, errors.New("invalid screenshot name")
		}
		return artifact(dir, filepath.Join("screenshots", args.Name), w.cfg.screenshotLimit)
	case "assessment":
		b, err := w.evidence(args, dir)
		if err != nil {
			return []byte(`{"error":"Missing or invalid assessment evidence on the worker"}`), nil
		}
		return b, nil
	case "cancel":
		ok, err := w.sessions.cancel(ctx, args.ID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(ok)
	}
	return nil, errors.New("unknown operator request")
}
func (w *worker) reply(ctx context.Context, cmd operatorCommand) {
	if !uuidPattern.MatchString(cmd.ID) {
		log.Print("invalid operator request ID")
		return
	}
	b, err := w.execute(ctx, cmd)
	code := 200
	if errors.Is(err, os.ErrNotExist) {
		code, b = 404, nil
	} else if err != nil {
		log.Printf("worker could not handle %s: %T", cmd.Operation, err)
		code, b = 503, nil
	}
	err = w.core.post(ctx, "replies/"+cmd.ID, url.Values{"code": {fmt.Sprint(code)}}, b, nil)
	if err != nil && !statusIs(err, 404) && ctx.Err() == nil {
		log.Printf("operator reply failed: %T", err)
	}
}
