package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"path/filepath"
	"sync"
	"time"
)

type announcement struct{ id, tag string }
type downloadReport struct {
	ID      string `json:"id"`
	State   string `json:"state"`
	Message string `json:"message"`
}
type sentReport struct {
	digest string
	at     time.Time
}

type logosLink struct {
	endpoint, key, kind, directory string
	wake                           chan struct{}
	storagePaused                  bool
	workers                        sync.WaitGroup
	mu                             sync.Mutex
	rejected                       []map[string]string
	known                          string
	next                           *announcement
	download                       *downloadReport
	// Only the reporter goroutine owns acknowledgement and backoff state.
	sent map[string]sentReport
}

func newLogosLink(e engine) *logosLink {
	base := serviceURL("LOGOS_URL", "/api/deployments/deployer")
	credential := "DEPLOYER_KEY"
	if e.kind == "worker" {
		credential = "NODE_KEY"
	}
	key := setting(credential, "")
	if base == "" || key == "" {
		return nil
	}
	return &logosLink{endpoint: base, key: key, kind: e.kind, directory: filepath.Join(stateDirectory(), "deployments"), wake: make(chan struct{}, 1), sent: make(map[string]sentReport)}
}

func startLogosLink(ctx context.Context, e engine) *logosLink {
	l := newLogosLink(e)
	if l == nil {
		return nil
	}
	l.workers.Go(func() { l.intake(ctx) })
	l.workers.Go(func() { l.reporter(ctx) })
	return l
}

// Let both requests unwind and persist any reply already received at shutdown.
// Bound the grace period in case the state directory is unavailable.
func (l *logosLink) join() {
	done := make(chan struct{})
	go func() {
		l.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		log.Print("Timed out waiting for the deployment link to stop")
	}
}

func (l *logosLink) post(ctx context.Context, call string, body map[string]any, timeout time.Duration) (map[string]any, error) {
	body["kind"], body["version"] = l.kind, "0.1.0"
	return postService(ctx, l.endpoint, call, l.key, body, timeout)
}
func (l *logosLink) notify() {
	select {
	case l.wake <- struct{}{}:
	default:
	}
}
func retryAfter(failures int, first time.Duration) time.Duration {
	return min(5*time.Minute, first<<min(max(0, failures-1), 10))
}

func (l *logosLink) intake(ctx context.Context) {
	failures := 0
	lastProblem := ""
	for ctx.Err() == nil {
		start := time.Now()
		wait := interval("ORDER_WAIT_S", 25*time.Second, false)
		body := map[string]any{"wait_s": wait.Seconds()}
		if l.kind == "worker" {
			body["known_prefetch"] = l.known
		}
		resp, err := l.post(ctx, "poll", body, wait+interval("ORDER_TIMEOUT_MARGIN_S", 15*time.Second, false))
		if err == nil {
			err = l.accept(resp)
		}
		pause := time.Second - time.Since(start)
		if err != nil {
			failures++
			pause = retryAfter(failures, 5*time.Second)
			if err.Error() != lastProblem && ctx.Err() == nil {
				log.Print(err)
				lastProblem = err.Error()
			}
		} else {
			failures = 0
			lastProblem = ""
		}
		if waitContext(ctx, pause) != nil {
			return
		}
	}
}

func field(obj map[string]any, key string) string {
	if obj[key] == nil {
		return ""
	}
	if s, ok := obj[key].(string); ok {
		return s
	}
	return fmt.Sprint(obj[key])
}

func (l *logosLink) submitOrder(id string, order map[string]any) error {
	tag := field(order, "tag")
	kind := clipText(field(order, "kind"), 16)
	if err := validateID(id); err != nil {
		return err
	}
	if err := validateTag(tag); err != nil {
		return err
	}
	if kind != "" && kind != l.kind {
		return fmt.Errorf("this is a %s host, and the order is for a %s host", l.kind, kind)
	}
	r := newRecord(l.directory, id, tag, clipText(field(order, "requested_by"), 300))
	r["from_logos"] = true
	_, err := submitRecord(l.directory, r)
	return err
}

func (l *logosLink) accept(reply map[string]any) error {
	var storageErr error
	items, _ := reply["orders"].([]any)
	rejections := []map[string]string{}
	for _, item := range items[:min(len(items), 20)] {
		o, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := clipText(field(o, "id"), 64)
		err := l.submitOrder(id, o)
		// A rejection permanently closes the step. The record may already
		// exist or the order may be withdrawn before storage recovers.
		// Retry the poll so only orders still offered can be accepted.
		if _, failed := errors.AsType[*fs.PathError](err); failed {
			storageErr = err
			continue
		}
		if err != nil && id != "" {
			rejections = append(rejections, map[string]string{"id": id, "rejected": clipText(err.Error(), 300)})
		}
	}
	l.mu.Lock()
	l.rejected = append(l.rejected, rejections...)
	a, _ := reply["prefetch"].(map[string]any)
	id := clipText(field(a, "id"), 64)
	if id == "" {
		l.next = nil
	} else if id != l.known {
		l.known = id
		tag := field(a, "tag")
		l.next = nil
		if l.kind == "worker" && validateTag(tag) == nil {
			l.next = &announcement{id, tag}
		}
	}
	l.mu.Unlock()
	if len(items) > 0 {
		l.notify()
	}
	return storageErr
}

func (l *logosLink) prefetch(ctx context.Context, e engine) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	a := l.next
	l.next = nil
	l.mu.Unlock()
	if a == nil {
		return false
	}
	report := func(state, message string) {
		l.mu.Lock()
		l.download = &downloadReport{a.id, state, clipText(message, 300)}
		l.mu.Unlock()
		l.notify()
	}
	report("downloading", "")
	if err := e.prefetch(ctx, a.tag); err != nil {
		// Pull failures already include progress in the worker log. Failures
		// inspecting images and preparing Compose also need a local warning.
		if _, ok := errors.AsType[*dockerFailure](err); ok && ctx.Err() == nil {
			log.Printf("An early download of tag %s failed: %s", a.tag, dockerTail(err, 4))
		}
		report("failed", err.Error())
	} else {
		report("downloaded", "")
	}
	return true
}

func drainSeconds(r Record) any {
	a, b := r.stringValue("cordoned_at"), r.stringValue("drained_at")
	if a == "" || b == "" {
		return nil
	}
	start, err1 := time.Parse(time.RFC3339Nano, a)
	end, err2 := time.Parse(time.RFC3339Nano, b)
	if err1 != nil || err2 != nil {
		return 0
	}
	return max(0, int(end.Sub(start).Seconds()))
}

func reportFields(r Record) map[string]any {
	return map[string]any{"outcome": r["outcome"], "failure": r["failure"], "message": clipText(r.stringValue("message"), 1500),
		"requested_by": clipText(r.stringValue("requested_by"), 300), "drained_requests": r["drained_requests"],
		"drain_seconds": drainSeconds(r), "sole_replica_models": r["sole_replica_models"]}
}

func snapshot(r Record) map[string]any {
	data := reportFields(r)
	for _, k := range []string{"id", "phase", "requested_at", "started_at", "finished_at"} {
		data[k] = r[k]
	}
	data["failure_logs"] = failureLogTail(r.stringValue("failure_logs"))
	events, _ := r["events"].([]any)
	all := make([]map[string]string, 0, len(events))
	for _, item := range events {
		ev, _ := item.(map[string]any)
		all = append(all, map[string]string{"at": field(ev, "at"), "phase": field(ev, "phase"), "note": clipText(field(ev, "note"), 300)})
	}
	data["events"] = all
	return data
}
func reportDigest(r Record) string {
	events, _ := r["events"].([]any)
	last := ""
	if len(events) > 0 {
		ev, _ := events[len(events)-1].(map[string]any)
		last = field(ev, "at")
	}
	return fmt.Sprintf("%s/%s/%d/%s", r.stringValue("phase"), r.stringValue("outcome"), len(events), last)
}

func markReported(directory string, sent Record) error {
	r, err := loadRecord(directory, sent.stringValue("id"))
	if err != nil || r == nil || r["phase"] != "done" || r["reported_at"] != nil {
		return err
	}
	// Pruning can free an identifier while the report is in flight.
	// The response belongs to the original deployment only.
	if (r["from_logos"] == true) != (sent["from_logos"] == true) {
		return nil
	}
	for _, field := range []string{"tag", "requested_at", "finished_at"} {
		if r.stringValue(field) != sent.stringValue(field) {
			return nil
		}
	}
	r["reported_at"] = utcNow()
	return saveRecord(directory, r)
}

func (l *logosLink) report(ctx context.Context) error {
	now := time.Now()
	l.mu.Lock()
	rejections := append([]map[string]string(nil), l.rejected...)
	download := l.download
	l.mu.Unlock()
	all, err := listRecords(l.directory)
	if err != nil {
		return err
	}
	due := []Record{}
	payload := []any{}
	for _, r := range all {
		if r["from_logos"] != true {
			continue
		}
		if r["phase"] == "done" {
			if l.storagePaused || r["reported_at"] != nil || elapsed(r.stringValue("finished_at")) > 24*time.Hour {
				continue
			}
		} else if s, ok := l.sent[r.stringValue("id")]; ok && s.digest == reportDigest(r) && now.Sub(s.at) < interval("REPORT_INTERVAL_S", 20*time.Second, false) {
			continue
		}
		due = append(due, r)
		view := snapshot(r)
		if l.storagePaused {
			view["message"] = "Deployment paused until the manager can write to its state directory."
		}
		payload = append(payload, view)
	}
	for _, r := range rejections {
		payload = append(payload, r)
	}
	if len(payload) == 0 && download == nil {
		return nil
	}
	body := map[string]any{"deployments": payload}
	if download != nil {
		body["early_download"] = download
	}
	answer, err := l.post(ctx, "report", body, interval("ORDER_TIMEOUT_MARGIN_S", 15*time.Second, false)+10*time.Second)
	if err != nil {
		return err
	}
	acked := map[string]bool{}
	if ids, ok := answer["acked"].([]any); ok {
		for _, id := range ids {
			acked[fmt.Sprint(id)] = true
		}
	}
	for _, r := range due {
		id := r.stringValue("id")
		if !acked[id] {
			continue
		}
		if r["phase"] == "done" {
			if err = markReported(l.directory, r); err != nil {
				return err
			}
			delete(l.sent, id)
		} else {
			l.sent[id] = sentReport{reportDigest(r), now}
		}
	}
	l.mu.Lock()
	remaining := l.rejected[:0]
	for i, item := range l.rejected {
		if i >= len(rejections) || !acked[item["id"]] {
			remaining = append(remaining, item)
		}
	}
	l.rejected = remaining
	if l.download == download {
		l.download = nil
	}
	l.mu.Unlock()
	return nil
}

func (l *logosLink) reporter(ctx context.Context) {
	const reportLoop = 2 * time.Second
	failures := 0
	lastProblem := ""
	for ctx.Err() == nil {
		start := time.Now()
		if err := l.report(ctx); err != nil {
			failures++
			if err.Error() != lastProblem && ctx.Err() == nil {
				log.Print(err)
				lastProblem = err.Error()
			}
			// The retry window starts with the attempt, including the HTTP timeout.
			delay := retryAfter(failures, 5*time.Second) - time.Since(start)
			if waitContext(ctx, max(reportLoop, delay)) != nil {
				return
			}
			continue
		}
		failures = 0
		lastProblem = ""
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		case <-time.After(reportLoop):
		}
	}
}
