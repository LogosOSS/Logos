package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type queueLease struct {
	id                     int64
	key                    gatewayKey
	publicID, file, runner string
	logLevel               string
	deadline               time.Time
	cancelled              bool
}

type queueLine struct {
	customID, path string
	body           json.RawMessage
}

const batchLineTimeoutMessage = "Batch line execution deadline exceeded"

type queuedDispatch func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header)

func (g *Gateway) claimQueue(ctx context.Context, ttl int) (queueLease, error) {
	var b queueLease
	b.runner = queueID("runner")
	err := g.db.QueryRowContext(ctx, `UPDATE batch_objects SET
		status=CASE WHEN status='validating' THEN 'in_progress' ELSE status END,
		started_at=coalesce(started_at,now()),runner_id=$1,lease_expires_at=now()+$2 * interval '1 second',updated_at=now()
		WHERE id=(SELECT id FROM batch_objects WHERE kind='batch' AND execution='logos'
		AND status IN ('validating','in_progress','cancelling') AND
		(runner_id IS NULL OR lease_expires_at IS NULL OR lease_expires_at<=now())
		ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING id,upstream_id,coalesce(input_file_id,''),coalesce(api_key_id,0),coalesce(team_id,0),coalesce(user_id,0),
		coalesce(log_level::text,''),created_at+interval '24 hours',(cancel_requested OR status='cancelling')`, b.runner, ttl).
		Scan(&b.id, &b.publicID, &b.file, &b.key.id, &b.key.team, &b.key.user, &b.logLevel, &b.deadline, &b.cancelled)
	return b, err
}

// Bound the number of input files resident per process and share the inference
// slots between them. A long line or a rate-limited batch lets other batches progress.
func (g *Gateway) startCloudQueue(ctx context.Context) {
	n := batchSetting("LOGOS_BATCH_LOCAL_CONCURRENCY", 8)
	ttl := batchSetting("LOGOS_BATCH_LEASE_TTL_S", 600)
	poll := time.Duration(batchSetting("LOGOS_BATCH_LOCAL_POLL_INTERVAL_S", 15)) * time.Second
	slots := make(chan struct{}, n)
	go func() {
		var workers sync.WaitGroup
		defer workers.Wait()
		done := make(chan struct{}, min(n, 20))
		active := 0
		for ctx.Err() == nil {
			for active < cap(done) && ctx.Err() == nil && g.deploy.takesWork() {
				// Counted before the claim, so a deployer never sees zero batches while one is being claimed.
				g.deploy.batches.Add(1)
				b, err := g.claimQueue(ctx, ttl)
				if err != nil {
					g.deploy.batches.Add(-1)
					if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
						log.Printf("claim batch: %v", err)
					}
					break
				}
				active++
				workers.Add(1)
				go func() {
					defer workers.Done()
					defer g.deploy.batches.Add(-1)
					if err := g.runQueue(ctx, b, ttl, slots, g.executeQueued); err != nil && ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
						log.Printf("execute batch %d: %v", b.id, err)
					}
					done <- struct{}{}
				}()
			}
			select {
			case <-ctx.Done():
				return
			case <-done:
				active--
			case <-time.After(poll):
			}
		}
	}()
}

func queueInput(content []byte) ([]queueLine, error) {
	var lines []queueLine
	_, err := inspectBatchLines(content, func(line, body object, name, endpoint string) error {
		lines = append(lines, queueLine{batchText(line["custom_id"]), "/v1/" + endpoint, line["body"]})
		return nil
	})
	return lines, err
}

func (g *Gateway) runQueue(ctx context.Context, b queueLease, ttl int, slots chan struct{}, dispatch queuedDispatch) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Stop admitting new lines on cancellation/expiry, but let already
	// admitted responses reach their ordinary billing and checkpoint paths.
	admit, stop := context.WithDeadline(ctx, b.deadline)
	defer stop()
	// An instance that leaves service starts no further line, and leaves the rest to the one that takes over.
	retired := g.deploy.retirement()
	unwatch := context.AfterFunc(retired, stop)
	defer unwatch()
	if b.cancelled || retired.Err() != nil {
		stop()
	}

	heartbeatDone := make(chan struct{})
	var beat sync.WaitGroup
	beat.Add(1)
	go func() {
		defer beat.Done()
		interval := min(5*time.Second, time.Duration(ttl)*time.Second/3)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		renewed := time.Now()
		for {
			select {
			case <-heartbeatDone:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			var cancelled bool
			query, done := context.WithTimeout(ctx, interval)
			err := g.db.QueryRowContext(query, `UPDATE batch_objects SET lease_expires_at=now()+$3*interval '1 second',updated_at=now()
				WHERE id=$1 AND runner_id=$2 RETURNING (cancel_requested OR status='cancelling')`, b.id, b.runner, ttl).Scan(&cancelled)
			done()
			if err != nil {
				// A database that is being replaced does not answer for a moment, and the lease still holds.
				if !errors.Is(err, sql.ErrNoRows) && time.Since(renewed) < time.Duration(ttl)*time.Second/2 {
					continue
				}
				cancel()
				return
			}
			renewed = time.Now()
			if cancelled {
				stop()
			}
		}
	}()
	defer func() { close(heartbeatDone); beat.Wait() }()
	var content []byte
	err := g.db.QueryRowContext(ctx, `SELECT f.content FROM batch_file_contents f JOIN batch_objects o ON o.id=f.batch_object_id
		WHERE o.kind='file' AND o.execution='logos' AND o.upstream_id=$1 AND EXISTS(
		SELECT FROM api_keys WHERE id=$2 AND is_active AND internal_service IS NULL)`, b.file, b.key.id).Scan(&content)
	if errors.Is(err, sql.ErrNoRows) {
		return g.finalizeQueue(ctx, b, nil, "failed")
	}
	if err != nil {
		return err
	}
	lines, err := queueInput(content)
	if err != nil {
		return g.finalizeQueue(ctx, b, nil, "failed")
	}
	rows, err := g.db.QueryContext(ctx, `SELECT custom_id FROM batch_line_results WHERE batch_object_id=$1`, b.id)
	if err != nil {
		return err
	}
	finished := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		finished[id] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	// The lines that have a result. A batch that stops early for another instance has fewer than it has lines.
	var saved atomic.Int64
	for _, line := range lines {
		if finished[line.customID] {
			saved.Add(1)
		}
	}
	pending := make(chan queueLine)
	var workers sync.WaitGroup
	var first sync.Once
	var workErr error
	for range min(cap(slots), len(lines)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for line := range pending {
				status, body, ok := runQueueLine(ctx, admit, b, line, slots, dispatch)
				if !ok {
					return
				}
				result, failed := queueResult(line.customID, status, body)
				cancelled, err := g.saveLine(ctx, b, line.customID, result, failed, ttl)
				if err != nil {
					first.Do(func() { workErr = err })
					cancel()
					return
				}
				saved.Add(1)
				if cancelled {
					stop()
					return
				}
			}
		}()
	}
sendLines:
	for _, line := range lines {
		if finished[line.customID] {
			continue
		}
		select {
		case <-admit.Done():
			break sendLines
		case pending <- line:
		}
	}
	close(pending)
	workers.Wait()
	if workErr != nil {
		return workErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if retired.Err() != nil && saved.Load() < int64(len(lines)) {
		return g.releaseQueue(ctx, b)
	}
	return g.finalizeQueue(ctx, b, lines, "completed")
}

// releaseQueue gives up the lease of an unfinished batch, so that another instance goes on with it at once.
func (g *Gateway) releaseQueue(ctx context.Context, b queueLease) error {
	_, err := g.db.ExecContext(ctx, `UPDATE batch_objects SET runner_id=NULL,lease_expires_at=NULL,updated_at=now() WHERE id=$1 AND runner_id=$2`, b.id, b.runner)
	return err
}

// saveLine checkpoints a finished line. The line is paid for already, so a database that does not answer for a moment
// is asked again for as long as the lease holds.
func (g *Gateway) saveLine(ctx context.Context, b queueLease, custom string, row []byte, failed bool, ttl int) (bool, error) {
	until := time.Now().Add(time.Duration(ttl) * time.Second / 2)
	for pause := 100 * time.Millisecond; ; pause = min(10*time.Second, 2*pause) {
		cancelled, err := g.checkpointQueue(ctx, b, custom, row, failed, ttl)
		if err == nil || errors.Is(err, sql.ErrNoRows) || time.Now().Add(pause).After(until) {
			return cancelled, err
		}
		select {
		case <-ctx.Done():
			return false, err
		case <-time.After(pause):
		}
	}
}

func runQueueLine(ctx, admit context.Context, b queueLease, line queueLine, slots chan struct{}, dispatch queuedDispatch) (int, []byte, bool) {
	h := http.Header{}
	if b.logLevel != "" {
		h.Set("Logos-Logging", b.logLevel)
	}
	if _, bad := parseObject(line.body)["_logos_multipart"]; bad {
		return 400, []byte(`{"error":{"message":"Unsupported request field '_logos_multipart'"}}`), true
	}
	backoff := time.Second
	for admit.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-admit.Done():
			return 0, nil, false
		}
		if admit.Err() != nil {
			<-slots
			return 0, nil, false
		}
		// A cancellation request stops admissions, while an admitted attempt
		// may finish until its own timeout or the batch completion deadline.
		deadline := time.Now().Add(asyncExecutionTimeout())
		if b.deadline.Before(deadline) {
			deadline = b.deadline
		}
		execution, finish := context.WithDeadline(ctx, deadline)
		status, body, responseHeader := dispatch(execution, b.key.id, line.path, h, line.body)
		timedOut := errors.Is(execution.Err(), context.DeadlineExceeded)
		finish()
		<-slots
		if ctx.Err() != nil {
			return 0, nil, false
		}
		if timedOut {
			return http.StatusGatewayTimeout, []byte(`{"error":{"message":"` + batchLineTimeoutMessage + `"}}`), true
		}
		if status != 429 {
			return status, body, true
		}
		delay := backoff
		if s, err := strconv.ParseFloat(responseHeader.Get("Retry-After"), 64); err == nil && s > 0 && s < float64(math.MaxInt64)/float64(time.Second) {
			delay = max(time.Millisecond, time.Duration(s*float64(time.Second)))
		}
		select {
		case <-time.After(delay):
		case <-admit.Done():
			return 0, nil, false
		}
		backoff = min(time.Minute, backoff*2)
	}
	return 0, nil, false
}

func queueResult(custom string, status int, body []byte) ([]byte, bool) {
	failed := status >= 400
	var message string
	var payload any = json.RawMessage(body)
	if !json.Valid(body) {
		if len(body) == 0 {
			payload = nil
		} else {
			payload = string(body)
		}
	}
	if failed {
		var envelope struct{ Error struct{ Message string } }
		_ = json.Unmarshal(body, &envelope)
		message = envelope.Error.Message
		if message == "" {
			message = fmt.Sprintf("request failed with %d", status)
		}
	}
	row := map[string]any{"id": queueID("resp"), "custom_id": custom, "response": map[string]any{"status_code": status, "request_id": nil, "body": payload}, "error": nil}
	if failed {
		row["error"] = map[string]string{"code": strconv.Itoa(status), "message": message}
	}
	out, _ := json.Marshal(row)
	return out, failed
}

// Fence checkpoint insertion and the corresponding progress counters with the
// same locked lease. A competing replica can only claim before or after commit.
func (g *Gateway) checkpointQueue(ctx context.Context, b queueLease, custom string, row []byte, failed bool, ttl int) (bool, error) {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var cancelled bool
	err = tx.QueryRowContext(ctx, `SELECT (cancel_requested OR status='cancelling') FROM batch_objects WHERE id=$1 AND runner_id=$2 FOR UPDATE`, b.id, b.runner).Scan(&cancelled)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO batch_line_results(batch_object_id,custom_id,row,finished_at) VALUES($1,$2,$3::jsonb,now()) ON CONFLICT DO NOTHING`, b.id, custom, string(row))
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE batch_objects SET completed_requests=coalesce(completed_requests,0)+CASE WHEN $2 THEN 0 ELSE $3::int END,
		failed_requests=coalesce(failed_requests,0)+CASE WHEN $2 THEN $3::int ELSE 0 END,
		lease_expires_at=now()+$4 * interval '1 second',updated_at=now() WHERE id=$1`, b.id, failed, count, ttl)
	if err != nil {
		return false, err
	}
	return cancelled, tx.Commit()
}

func (g *Gateway) finalizeQueue(ctx context.Context, b queueLease, lines []queueLine, status string) error {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cancelled, expired bool
	err = tx.QueryRowContext(ctx, `SELECT (cancel_requested OR status='cancelling'),created_at+interval '24 hours'<=now() FROM batch_objects WHERE id=$1 AND runner_id=$2 FOR UPDATE`, b.id, b.runner).Scan(&cancelled, &expired)
	if err != nil {
		return err
	}
	var fileID any
	var completed, failed int
	if status != "failed" {
		if expired {
			status = "expired"
		} else if cancelled {
			status = "cancelled"
		}
		ids := make([]string, 0, len(lines))
		for _, line := range lines {
			ids = append(ids, line.customID)
		}
		encoded, _ := json.Marshal(ids)
		rows, err := tx.QueryContext(ctx, `SELECT r.row::text, r.row->'error' IS DISTINCT FROM 'null'::jsonb
			FROM jsonb_array_elements_text($2::jsonb) WITH ORDINALITY AS input(custom_id,position)
			JOIN batch_line_results r ON r.batch_object_id=$1 AND r.custom_id=input.custom_id ORDER BY input.position`, b.id, string(encoded))
		if err != nil {
			return err
		}
		var output bytes.Buffer
		for rows.Next() {
			var row []byte
			var bad bool
			if err := rows.Scan(&row, &bad); err != nil {
				rows.Close()
				return err
			}
			output.Write(row)
			output.WriteByte('\n')
			if bad {
				failed++
			} else {
				completed++
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if status == "completed" && completed+failed != len(lines) {
			return errors.New("batch finalization missing checkpoints")
		}
		id := queueID("file")
		if err := storeQueueFile(ctx, tx, b.key, id, b.publicID+"_output.jsonl", "batch_output", output.Bytes(), nil); err != nil {
			return err
		}
		fileID = id
	}
	_, err = tx.ExecContext(ctx, `UPDATE batch_objects SET status=$2,output_file_id=$3,completed_requests=$4,failed_requests=$5,
		runner_id=NULL,lease_expires_at=NULL,finished_at=now(),settled_at=now(),updated_at=now() WHERE id=$1`, b.id, status, fileID, completed, failed)
	if err != nil {
		return err
	}
	return tx.Commit()
}
