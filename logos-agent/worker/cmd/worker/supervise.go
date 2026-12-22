package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (s *sessionManager) get(ctx context.Context, id int64) (record, error) {
	var r record
	err := s.w.core.store(ctx, "get_session", record{"session_id": id}, false, &r)
	return r, err
}
func (s *sessionManager) recoverJob(ctx context.Context, id int64, row record, c containerRow) error {
	status := stringAt(row, "status")
	if c.ID == "" {
		switch status {
		case "starting":
			_, err := os.Stat(filepath.Join(s.w.cfg.state, fmt.Sprint(id), "agent-create-intent"))
			if errors.Is(err, os.ErrNotExist) {
				s.startJob(id, func(ctx context.Context) { s.launch(ctx, row) })
				return nil
			}
		case "finalizing":
			s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, 0, "") })
			return nil
		}
		s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, -1, "the session container disappeared") })
		return nil
	}
	fields := record{"container_id": c.ID}
	if stringAt(row, "branch_name") == "" {
		fields["branch_name"] = branchName(id, stringAt(row, "workspace_name"))
	}
	if c.State == "created" {
		if status != "starting" {
			s.startJob(id, func(ctx context.Context) { s.settle(ctx, row, -1, "container was created but never started") })
			return nil
		}
		if err := s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(c.ID)+"/start", nil, nil); err != nil {
			return err
		}
		c.State = "running"
	}
	if c.State == "running" || c.State == "paused" {
		target := c.State
		if status == "starting" && target == "paused" {
			ok, err := s.transition(ctx, id, "running", fields)
			if err != nil {
				return err
			}
			if !ok {
				return s.stopContainer(ctx, c)
			}
		}
		if status != target || stringAt(row, "container_id") != c.ID {
			ok, err := s.transition(ctx, id, target, fields)
			if err != nil {
				return err
			}
			if !ok {
				return s.stopContainer(ctx, c)
			}
		}
		s.startJob(id, func(ctx context.Context) { s.supervise(ctx, id, c.ID) })
		return nil
	}
	if status == "starting" {
		ok, err := s.transition(ctx, id, "running", fields)
		if err != nil {
			return err
		}
		if !ok {
			return s.stopContainer(ctx, c)
		}
	}
	s.startJob(id, func(ctx context.Context) { s.supervise(ctx, id, c.ID) })
	return nil
}
func (s *sessionManager) maintain(ctx context.Context) error {
	var errs []error
	checks := []struct {
		name string
		args record
	}{{"sessions_awaiting_checks", record{}}, {"sessions_owing_a_replacement", record{"max_attempts": 3, "since": time.Now().UTC().Add(-6 * time.Hour).Format(time.RFC3339Nano)}}, {"sessions_owing_a_reply", record{"max_attempts": 5}}, {"disposable_workspaces", record{"idle_before": time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)}}}
	for _, check := range checks {
		var rows []record
		if err := s.w.core.store(ctx, check.name, check.args, false, &rows); err != nil {
			errs = append(errs, err)
			continue
		}
		for _, r := range rows {
			if err := s.handleMaintenance(ctx, check.name, r); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
func (s *sessionManager) supervise(ctx context.Context, id int64, cid string) {
	logging, stop := context.WithCancel(ctx)
	logsDone := make(chan struct{})
	go func() {
		defer close(logsDone)
		if err := s.logs(logging, id, cid); err != nil && logging.Err() == nil {
			log.Printf("worker cannot collect session %d logs: %v", id, err)
		}
	}()
	defer func() { stop(); <-logsDone }()
	budget := time.Duration(envFloat("LOGOS_AGENT_SESSION_TIMEOUT_S", 0) * float64(time.Second))
	remaining := budget
	last := time.Now()
	paused := false
	for ctx.Err() == nil {
		now := time.Now()
		var status struct {
			State struct {
				Status   string
				ExitCode int
			}
		}
		err := s.w.engine.request(ctx, "GET", "/containers/"+url.PathEscape(cid)+"/json", nil, &status)
		row, lookupErr := s.get(ctx, id)
		if lookupErr != nil || row == nil {
			return
		}
		if err != nil {
			if statusIs(err, 404) {
				s.settle(ctx, row, -1, "the session container disappeared")
				return
			}
			if wait(ctx, time.Second) != nil {
				return
			}
			continue
		}
		if status.State.Status == "exited" || status.State.Status == "dead" {
			s.settle(ctx, row, status.State.ExitCode, "")
			return
		}
		if stringAt(row, "status") == "cancelled" || strings.HasPrefix(stringAt(row, "error"), "cancel_requested:") {
			if stringAt(row, "status") == "cancelled" {
				_ = s.cleanupID(ctx, id, s.w.cfg.defaultMB)
			} else {
				s.tasks.Go(func() { _, _ = s.cancel(s.ctx, id) })
			}
			return
		}
		if status.State.Status == "running" {
			if since, err := time.Parse(time.RFC3339Nano, stringAt(row, "active_since")); err == nil {
				s.publishActiveOrigin(id, since, row)
			}
		}
		// The interval since the last poll belongs to the previous observation.
		// A just-resumed session must not pay for time it spent paused.
		if budget > 0 && !paused {
			remaining -= now.Sub(last)
			if remaining <= 0 {
				seconds := strconv.FormatFloat(budget.Seconds(), 'f', -1, 64)
				_ = s.event(ctx, id, "error", record{"message": fmt.Sprintf("session exceeded %ss, stopping", seconds)})
				_ = s.w.engine.request(ctx, "POST", "/containers/"+url.PathEscape(cid)+"/stop?t=10", nil, nil)
				s.settle(ctx, row, -1, fmt.Sprintf("the session ran past its %ss budget and was stopped", seconds))
				return
			}
		}
		last, paused = now, status.State.Status == "paused"
		s.collectActivity(ctx, id, row)
		interval := 5 * time.Second
		if remaining > 0 {
			interval = min(interval, max(time.Second, remaining))
		}
		if wait(ctx, interval) != nil {
			return
		}
	}
}

var usagePattern = regexp.MustCompile(`^\[usage\] in=(\d+)(?: out=(\d+))?$`)

func (s *sessionManager) logs(ctx context.Context, id int64, cid string) error {
	q := url.Values{"follow": {"true"}, "stdout": {"true"}, "stderr": {"true"}, "timestamps": {"false"}}
	req, err := http.NewRequestWithContext(ctx, "GET", "http://docker/v1.45/containers/"+url.PathEscape(cid)+"/logs?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: s.w.engine.http.Transport}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		return fmt.Errorf("Docker logs returned %d", res.StatusCode)
	}
	input, output := io.Pipe()
	defer input.Close()
	go func() {
		var header [8]byte
		for {
			if _, err := io.ReadFull(res.Body, header[:]); err != nil {
				_ = output.CloseWithError(err)
				return
			}
			length := int64(binary.BigEndian.Uint32(header[4:]))
			if _, err := io.CopyN(output, res.Body, length); err != nil {
				_ = output.CloseWithError(err)
				return
			}
		}
	}()
	lines := make(chan string, 2000)
	go func() {
		defer close(lines)
		r := bufio.NewReaderSize(input, 16<<10)
		var line []byte
		for {
			fragment, more, err := r.ReadLine()
			if left := (16 << 10) - len(line); left > 0 {
				line = append(line, fragment[:min(len(fragment), left)]...)
			}
			if !more && len(line) > 0 {
				select {
				case lines <- string(line):
				case <-ctx.Done():
					return
				}
				line = line[:0]
			}
			if err != nil {
				return
			}
		}
	}()
	timer := time.NewTicker(500 * time.Millisecond)
	defer timer.Stop()
	batch := make([]string, 0, 20)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if err := s.event(ctx, id, "log", record{"lines": batch}); err != nil {
			return err
		}
		var in, out int64
		for _, line := range batch {
			if m := usagePattern.FindStringSubmatch(line); m != nil {
				v, _ := strconv.ParseInt(m[1], 10, 64)
				o, _ := strconv.ParseInt(m[2], 10, 64)
				in = max(in, v)
				out = max(out, o)
			}
		}
		batch = batch[:0]
		if in > 0 || out > 0 {
			return s.w.core.store(ctx, "update_session_usage", record{"session_id": id, "tokens_in": in, "tokens_out": out}, true, nil)
		}
		return nil
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if err := flush(); err != nil {
				return err
			}
		case line, open := <-lines:
			if !open {
				return flush()
			}
			batch = append(batch, line)
			if len(batch) >= 20 {
				if err := flush(); err != nil {
					return err
				}
			}
		}
	}
}
func (s *sessionManager) collectActivity(ctx context.Context, id int64, row record) {
	b, err := artifact(filepath.Join(s.w.cfg.artifacts, fmt.Sprint(id)), "activity.json", 1024)
	if err != nil {
		return
	}
	var a struct {
		Count   *int64 `json:"subagent_count"`
		Percent *int   `json:"progress_percent"`
		Elapsed *int64 `json:"progress_active_s"`
		Stamp   *int64 `json:"progress_reported_us"`
	}
	if json.Unmarshal(b, &a) != nil {
		return
	}
	args := record{"session_id": id, "count": nil, "percent": a.Percent, "elapsed": a.Elapsed, "reported": nil}
	if a.Count != nil && *a.Count > idAt(row, "subagent_count") && *a.Count < 1<<31 {
		args["count"] = *a.Count
	}
	if a.Percent != nil && a.Elapsed != nil && a.Stamp != nil && *a.Percent >= 0 && *a.Percent <= 100 && *a.Elapsed >= 0 && *a.Elapsed <= 1<<31 && *a.Stamp > 0 && *a.Stamp <= time.Now().Add(5*time.Second).UnixMicro() {
		stamp := time.UnixMicro(*a.Stamp).UTC()
		prev, _ := time.Parse(time.RFC3339Nano, stringAt(row, "progress_reported_at"))
		if stamp.After(prev) {
			args["reported"] = stamp.Format(time.RFC3339Nano)
		}
	}
	if args["reported"] != nil || args["count"] != nil {
		_ = s.w.core.store(ctx, "record_session_activity", args, true, nil)
	}
}

// The read-only clock inside the workspace advances only during running intervals.
func (s *sessionManager) publishActiveOrigin(id int64, since time.Time, row record) {
	var elapsed float64
	switch n := row["active_seconds"].(type) {
	case json.Number:
		var err error
		elapsed, err = n.Float64()
		if err != nil {
			return
		}
	case float64:
		elapsed = n
	case int:
		elapsed = float64(n)
	default:
		return
	}
	if elapsed < 0 {
		return
	}
	path := filepath.Join(s.w.cfg.state, fmt.Sprint(id), "active-origin")
	value := []byte(strconv.FormatFloat(float64(since.UnixMicro())/1e6-elapsed, 'f', 6, 64))
	if previous, err := os.ReadFile(path); err == nil && bytes.Equal(value, previous) {
		return
	}
	if err := writeAtomic(path, value, 0644); err != nil {
		log.Printf("cannot publish session %d active clock: %v", id, err)
	}
}
