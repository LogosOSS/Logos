package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type queueLease struct {
	id                     int64
	key                    gatewayKey
	publicID, file, runner string
	logLevel               string
	deadline               time.Time
	cancelled, resumed     bool
	acceptedLines          int
}

type queueLine struct {
	customID, path string
	body           json.RawMessage
}

const batchLineTimeoutMessage = "Batch line execution deadline exceeded"

var errQueueAdmissionTimeout = errors.New("batch admission timed out")
var errQueueLeaseExpired = errors.New("batch lease expired")

type queueAdmission func(context.Context, queueLease, string) (bool, error)

type queuedDispatch func(context.Context, int, string, http.Header, []byte) (int, []byte, http.Header)

func (g *Gateway) claimQueue(ctx context.Context, ttl int) (queueLease, error) {
	var b queueLease
	var databaseNow time.Time
	b.runner = queueID("runner")
	err := g.db.QueryRowContext(ctx, `WITH candidate AS (
		SELECT id AS batch_id, runner_id IS NOT NULL AS resumed FROM batch_objects
		WHERE kind='batch' AND execution='logos' AND status IN ('validating','in_progress','cancelling')
		AND (runner_id IS NULL OR lease_expires_at IS NULL OR lease_expires_at<=now())
		ORDER BY created_at,id LIMIT 1 FOR UPDATE SKIP LOCKED
	)
	UPDATE batch_objects SET status=CASE WHEN status='validating' THEN 'in_progress' ELSE status END,
		started_at=coalesce(started_at,now()),runner_id=$1,lease_expires_at=now()+$2 * interval '1 second',updated_at=now()
	FROM candidate WHERE id=candidate.batch_id
	RETURNING id,upstream_id,coalesce(input_file_id,''),coalesce(api_key_id,0),coalesce(team_id,0),coalesce(user_id,0),
		coalesce(log_level::text,''),created_at+interval '24 hours',clock_timestamp(),(cancel_requested OR status='cancelling'),candidate.resumed,total_requests`, b.runner, ttl).
		Scan(&b.id, &b.publicID, &b.file, &b.key.id, &b.key.team, &b.key.user, &b.logLevel, &b.deadline, &databaseNow, &b.cancelled, &b.resumed, &b.acceptedLines)
	if err == nil {
		// PostgreSQL also checks expiry at publication. Carry the remaining
		// duration onto the gateway's clock instead of comparing wall times.
		b.deadline = time.Now().Add(b.deadline.Sub(databaseNow))
	}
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
			for active < cap(done) && ctx.Err() == nil {
				b, err := g.claimQueue(ctx, ttl)
				if err != nil {
					if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
						log.Printf("claim batch: %v", err)
					}
					break
				}
				active++
				workers.Add(1)
				go func() {
					defer workers.Done()
					if err := g.runQueue(ctx, b, ttl, slots, g.executeQueuedInSlot); err != nil && ctx.Err() == nil && !errors.Is(err, sql.ErrNoRows) {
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

// The line limit applies at submission. A later configuration change must
// not invalidate a previously accepted batch or discard its paid results.
func queueInput(content []byte, acceptedLines int) ([]queueLine, error) {
	var lines []queueLine
	_, err := inspectBatchLinesWithLimit(content, acceptedLines, func(line, body object, name, endpoint string) error {
		lines = append(lines, queueLine{batchText(line["custom_id"]), "/v1/" + endpoint, line["body"]})
		return nil
	})
	return lines, err
}

func (g *Gateway) renewQueueLease(ctx context.Context, b queueLease, ttl int) (bool, error) {
	var cancelled bool
	err := g.db.QueryRowContext(ctx, `UPDATE batch_objects SET lease_expires_at=now()+$3*interval '1 second',updated_at=now()
    WHERE id=$1 AND runner_id=$2 RETURNING (cancel_requested OR status='cancelling')`, b.id, b.runner, ttl).Scan(&cancelled)
	return cancelled, err
}

func (g *Gateway) runQueue(parent context.Context, b queueLease, ttl int, slots chan struct{}, dispatch queuedDispatch) error {
	ctx, cancel := context.WithCancel(parent)
	// Stop admitting new lines on cancellation/expiry, but let already
	// admitted responses reach their ordinary billing and checkpoint paths.
	admit, stop := context.WithDeadline(ctx, b.deadline)
	defer stop()
	if b.cancelled {
		stop()
	}

	var beat sync.WaitGroup
	beat.Add(1)
	go func() {
		defer beat.Done()
		interval := min(5*time.Second, time.Duration(ttl)*time.Second/3)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			// A stalled heartbeat cannot protect a checkpoint beyond its lease.
			renew, done := context.WithTimeout(ctx, time.Duration(ttl)*time.Second)
			cancelled, err := g.renewQueueLease(renew, b, ttl)
			done()
			if err != nil {
				cancel()
				return
			}
			if cancelled {
				stop()
			}
		}
	}()
	stopHeartbeat := sync.OnceFunc(func() { cancel(); beat.Wait() })
	defer stopHeartbeat()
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
	lines, err := queueInput(content, b.acceptedLines)
	if err != nil {
		if !b.resumed || !errors.Is(err, errBatchCustomID) {
			lines = nil
		}
		return g.finalizeQueue(ctx, b, lines, "failed")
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

	// The claim can change while the runner reads the file and checkpoints.
	// Confirm ownership before any line can incur a charge.
	cancelled, err := g.renewQueueLease(ctx, b, ttl)
	if err != nil {
		return err
	}
	if cancelled {
		stop()
	}
	checkpoints, finish := queueCheckpointContext(parent, ctx)
	defer finish()
	check := func(ctx context.Context, b queueLease, custom string) (bool, error) {
		cancelled, finished, err := g.queueLineState(ctx, b, custom)
		if cancelled {
			stop()
		}
		return !cancelled && !finished, err
	}
	pending := make(chan queueLine)
	var workers sync.WaitGroup
	var failure queueWorkerFailure
	// A retry can observe expiry just before the heartbeat. Stop admitting
	// lines and recover the lease only to save already dispatched replies.
	// A competing claim wins if it has already changed the runner.
	var draining bool
	drain := sync.OnceValue(func() error {
		stop()
		renew, done := context.WithTimeout(ctx, 5*time.Second)
		defer done()
		_, err := g.renewQueueLease(renew, b, ttl)
		draining = err == nil
		return err
	})
	for range min(cap(slots), len(lines)) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for line := range pending {
				reply, err := g.runQueueLine(ctx, admit, b, line, slots, check, dispatch)
				var cancelled bool
				if err == nil && reply != nil {
					cancelled, err = g.checkpointQueueReply(checkpoints, b, line, reply, ttl)
				}
				if err != nil {
					if errors.Is(err, errQueueLeaseExpired) {
						if err = drain(); err == nil {
							failure.record(sql.ErrNoRows)
							return
						}
					}
					failure.record(err)
					if errors.Is(err, errQueueAdmissionTimeout) {
						// A slow admission check stops new work. Keep renewing
						// the lease while already admitted calls save their replies.
						stop()
					} else {
						cancel()
					}
					return
				}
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
	if draining {
		// Checkpoints extend the lease. Stop renewing before handing the
		// unfinished lines back, and never shorten a successor's lease.
		stopHeartbeat()
		release, done := context.WithTimeout(parent, 5*time.Second)
		defer done()
		_, err := g.db.ExecContext(release, `UPDATE batch_objects SET lease_expires_at=clock_timestamp()
 WHERE id=$1 AND runner_id=$2`, b.id, b.runner)
		if err != nil {
			failure.record(err)
		}
	}
	if failure.err != nil {
		return failure.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.finalizeQueue(ctx, b, lines, "completed")
}

// Lease loss stops unfinished calls. Completed replies may already have been
// billed, so allow their writes to drain for up to 30 seconds after that stop.
// Normal writes keep their existing deadline. Shutdown always stops both.
func queueCheckpointContext(parent, execution context.Context) (context.Context, context.CancelFunc) {
	checkpoints, cancel := context.WithCancel(parent)
	stop := context.AfterFunc(execution, func() {
		select {
		case <-checkpoints.Done():
		case <-time.After(30 * time.Second):
			cancel()
		}
	})
	return checkpoints, func() {
		stop()
		cancel()
	}
}

type queueWorkerFailure struct {
	mu  sync.Mutex
	err error
}

func (f *queueWorkerFailure) record(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// A lease transfer is routine. It must not hide a failed write from a
	// different worker finishing at the same time.
	if f.err == nil || errors.Is(f.err, sql.ErrNoRows) {
		f.err = err
	} else if !errors.Is(err, sql.ErrNoRows) {
		f.err = errors.Join(f.err, err)
	}
}

type queueReply struct {
	status int
	body   []byte
}

func (g *Gateway) checkpointQueueReply(ctx context.Context, b queueLease, line queueLine, reply *queueReply, ttl int) (bool, error) {
	result, failed := queueResult(line.customID, reply.status, reply.body)
	cancelled, err := g.checkpointDispatchedLine(ctx, b, line.customID, result, failed, ttl)
	if !g.rejectedQueueJSON(ctx, result, err) {
		return cancelled, err
	}
	// The provider may already have billed this request. Save a line error
	// under the same ownership rules instead of dispatching it again.
	result, _ = queueResult(line.customID, http.StatusBadGateway, []byte(queueStorageError))
	return g.checkpointDispatchedLine(ctx, b, line.customID, result, true, ttl)
}

// A slot wait or a rate-limit delay can outlast the lease or a cancellation
// even on the first runner. Check immediately before each dispatch. A late
// reply from another runner may also have filled the missing checkpoint.
func (g *Gateway) queueLineState(ctx context.Context, b queueLease, custom string) (cancelled, finished bool, err error) {
	query := g.db.QueryRowContext
	// An exclusive table lock can block even the first runner's plain SELECT.
	ctx, cancel := context.WithTimeoutCause(ctx, 5*time.Second, errQueueAdmissionTimeout)
	defer func() {
		// PostgreSQL may report a cancelled statement instead of a
		// context error. Preserve both the driver error and the cause.
		if err != nil && !errors.Is(err, sql.ErrNoRows) && context.Cause(ctx) == errQueueAdmissionTimeout {
			err = errors.Join(errQueueAdmissionTimeout, err)
		}
		cancel()
	}()
	if b.resumed {
		// A predecessor may already hold FOR UPDATE while storing a late
		// reply. Wait briefly, then read the result in a fresh snapshot.
		// A single locking SELECT would still see its initial snapshot.
		tx, err := g.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return false, false, err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "SELECT id FROM batch_objects WHERE id=$1 AND runner_id=$2 FOR KEY SHARE", b.id, b.runner); err != nil {
			return false, false, err
		}
		query = tx.QueryRowContext
	}
	var expired bool
	err = query(ctx, `SELECT coalesce(lease_expires_at<=clock_timestamp(),true), cancel_requested OR status='cancelling', EXISTS (
  SELECT FROM batch_line_results WHERE batch_object_id=$1 AND custom_id=$3
 ) FROM batch_objects WHERE id=$1 AND runner_id=$2
 AND status IN ('in_progress','cancelling')`, b.id, b.runner, custom).Scan(&expired, &cancelled, &finished)
	if err == nil && expired {
		return false, false, errQueueLeaseExpired
	}
	return
}

// The batch slot and the HTTP gateway slot are separate limits. Both must
// be available before the last lease, cancellation and checkpoint check.
func (g *Gateway) queueAttempt(ctx, admit context.Context, b queueLease, line queueLine, h http.Header, check queueAdmission, dispatch queuedDispatch) (*queueReply, http.Header, error) {
	deadline := time.Now().Add(asyncExecutionTimeout())
	if b.deadline.Before(deadline) {
		deadline = b.deadline
	}
	acquired := g.tryAcquire()
	if !acquired {
		wait, stop := context.WithDeadline(admit, deadline)
		acquired = g.acquireQueued(wait)
		stop()
	}
	if acquired {
		defer g.release()
	}
	if admit.Err() != nil {
		return nil, nil, nil
	}
	// Even a timed-out wait must not overwrite a completed line or a
	// cancellation with a synthetic timeout.
	allowed, err := check(admit, b, line.customID)
	if admit.Err() != nil {
		return nil, nil, nil
	}
	if err != nil || !allowed {
		return nil, nil, err
	}
	// Once admitted, a cancellation request must let the current attempt
	// finish. Losing ownership or shutting down still interrupts the call.
	execution, finish := context.WithDeadline(ctx, deadline)
	defer finish()
	if acquired && execution.Err() == nil {
		status, body, headers := dispatch(execution, b.key.id, line.path, h, line.body)
		if execution.Err() == nil {
			return &queueReply{status, body}, headers, nil
		}
	}
	if errors.Is(execution.Err(), context.Canceled) {
		return nil, nil, nil
	}
	return &queueReply{http.StatusGatewayTimeout, []byte(`{"error":{"message":"` + batchLineTimeoutMessage + `"}}`)}, nil, nil
}

func (g *Gateway) runQueueLine(ctx, admit context.Context, b queueLease, line queueLine, slots chan struct{}, check queueAdmission, dispatch queuedDispatch) (*queueReply, error) {
	h := http.Header{}
	if b.logLevel != "" {
		h.Set("Logos-Logging", b.logLevel)
	}
	if _, bad := parseObject(line.body)["_logos_multipart"]; bad {
		if admit.Err() != nil {
			return nil, nil
		}
		return &queueReply{400, []byte(`{"error":{"message":"Unsupported request field '_logos_multipart'"}}`)}, nil
	}
	backoff := time.Second
	for admit.Err() == nil {
		select {
		case slots <- struct{}{}:
		case <-admit.Done():
			return nil, nil
		}
		reply, responseHeader, err := g.queueAttempt(ctx, admit, b, line, h, check, dispatch)
		<-slots
		if err != nil || reply == nil || reply.status != http.StatusTooManyRequests {
			return reply, err
		}
		delay := backoff
		if s, err := strconv.ParseFloat(responseHeader.Get("Retry-After"), 64); err == nil && s > 0 && s < float64(math.MaxInt64)/float64(time.Second) {
			delay = max(time.Millisecond, time.Duration(s*float64(time.Second)))
		}
		select {
		case <-time.After(delay):
		case <-admit.Done():
			return nil, nil
		}
		backoff = min(time.Minute, backoff*2)
	}
	return nil, nil
}

// A serialization failure or deadlock aborts the transaction. Retry only
// the database write with the original reply and the same lease checks.
func (g *Gateway) checkpointDispatchedLine(ctx context.Context, b queueLease, custom string, row []byte, failed bool, ttl int) (bool, error) {
	const maxAttempts = 3
	for attempt := 1; ; attempt++ {
		cancelled, err := g.saveDispatchedLine(ctx, b, custom, row, failed, ttl)
		if err == nil || attempt == maxAttempts || ctx.Err() != nil || !checkpointRolledBack(err) {
			return cancelled, err
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(time.Duration(attempt) * 10 * time.Millisecond):
		}
	}
}

func checkpointRolledBack(err error) bool {
	var dbErr interface{ SQLState() string }
	if !errors.As(err, &dbErr) {
		return false
	}
	switch dbErr.SQLState() {
	case "40001", "40P01":
		return true
	default:
		return false
	}
}

// A finished line may already have incurred a charge when the lease changes.
// Save only a missing result while the batch is open. The new owner alone
// can update progress, renew its lease and publish the final output.
func (g *Gateway) saveDispatchedLine(ctx context.Context, b queueLease, custom string, row []byte, failed bool, ttl int) (bool, error) {
	cancelled, err := g.checkpointQueue(ctx, b, custom, row, failed, ttl)
	if !errors.Is(err, sql.ErrNoRows) {
		return cancelled, err
	}
	_, saveErr := g.db.ExecContext(ctx, `WITH active AS (
  SELECT id FROM batch_objects WHERE id=$1 AND runner_id<>$2
  AND status IN ('in_progress','cancelling') AND finished_at IS NULL AND output_file_id IS NULL FOR UPDATE
 )
 INSERT INTO batch_line_results(batch_object_id,custom_id,row,finished_at)
 SELECT id,$3,$4::jsonb,now() FROM active ON CONFLICT DO NOTHING`, b.id, b.runner, custom, string(row))
	if saveErr != nil {
		return false, saveErr
	}
	return false, err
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
	// A late insert by the predecessor has no progress count. If this owner
	// already dispatched the same line, its own answer takes precedence.
	res, err := tx.ExecContext(ctx, `INSERT INTO batch_line_results(batch_object_id,custom_id,row,finished_at)
		VALUES($1,$2,$3::jsonb,now()) ON CONFLICT (batch_object_id,custom_id)
		DO UPDATE SET row=excluded.row,finished_at=excluded.finished_at WHERE $4`, b.id, custom, string(row), b.resumed)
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
	publish := status != "failed"
	if publish {
		if expired {
			status = "expired"
		} else if cancelled {
			status = "cancelled"
		}
	} else {
		// A missing file or key closes the batch without publishing data.
		// Count durable rows after locking out late writes by the old owner.
		err = tx.QueryRowContext(ctx, `SELECT
			count(*) FILTER (WHERE row->'error' IS NOT DISTINCT FROM 'null'::jsonb),
			count(*) FILTER (WHERE row->'error' IS DISTINCT FROM 'null'::jsonb)
			FROM batch_line_results WHERE batch_object_id=$1`, b.id).Scan(&completed, &failed)
		if err != nil {
			return err
		}
		publish = len(lines) > 0 && completed+failed > 0
	}
	if publish {
		id := queueID("file")
		if len(lines) > 0 && lines[0].path == "/v1/images/generations" {
			completed, failed, err = publishImageResults(ctx, tx, b, id, lines)
		} else {
			completed, failed, err = publishQueueResults(ctx, tx, b, id, lines)
		}
		if err != nil {
			return err
		}
		if status == "completed" && completed+failed != len(lines) {
			return errors.New("batch finalization missing checkpoints")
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

func queueLineIDs(lines []queueLine) []byte {
	ids := make([]string, 0, len(lines))
	for _, line := range lines {
		ids = append(ids, line.customID)
	}
	encoded, _ := json.Marshal(ids)
	return encoded
}

// A batch of base64 images can exceed the size of one PostgreSQL bytea.
// Transfer checkpoints to the output file in the same transaction as the
// terminal status. Deleting the file then cascades to its individual rows.
func publishImageResults(ctx context.Context, tx *sql.Tx, b queueLease, id string, lines []queueLine) (int, int, error) {
	var file int64
	var completed, failed int
	err := tx.QueryRowContext(ctx, `INSERT INTO batch_objects
		(kind,upstream_id,execution,api_key_id,team_id,user_id,filename,status,endpoint,size_bytes)
		VALUES('file',$1,'logos',nullif($2,0),nullif($3,0),nullif($4,0),$5,'batch_output','/v1/images/generations',0)
		RETURNING id`, id, b.key.id, b.key.team, b.key.user, b.publicID+"_output.jsonl").Scan(&file)
	if err != nil {
		return 0, 0, err
	}
	// Only the ordered IDs belong in the file contents. Keep the images in
	// separate rows and retain their order even after the input is deleted.
	if _, err := tx.ExecContext(ctx, `INSERT INTO batch_file_contents(batch_object_id,content) VALUES($1,$2)`, file, queueLineIDs(lines)); err != nil {
		return 0, 0, err
	}
	err = tx.QueryRowContext(ctx, `WITH moved AS (
		UPDATE batch_line_results SET batch_object_id=$2 WHERE batch_object_id=$1
		RETURNING octet_length(row::text)+1 AS bytes, row->'error' IS DISTINCT FROM 'null'::jsonb AS bad
	), totals AS (
		SELECT coalesce(sum(bytes),0) AS bytes, count(*) FILTER (WHERE NOT bad) AS ok, count(*) FILTER (WHERE bad) AS failed FROM moved
	)
	UPDATE batch_objects SET size_bytes=totals.bytes FROM totals WHERE id=$2 RETURNING totals.ok, totals.failed`, b.id, file).Scan(&completed, &failed)
	return completed, failed, err
}

func publishQueueResults(ctx context.Context, tx *sql.Tx, b queueLease, id string, lines []queueLine) (int, int, error) {
	var completed, failed int
	rows, err := tx.QueryContext(ctx, `SELECT r.row::text, r.row->'error' IS DISTINCT FROM 'null'::jsonb
			FROM jsonb_array_elements_text($2::jsonb) WITH ORDINALITY AS input(custom_id,position)
			JOIN batch_line_results r ON r.batch_object_id=$1 AND r.custom_id=input.custom_id ORDER BY input.position`, b.id, string(queueLineIDs(lines)))
	if err != nil {
		return 0, 0, err
	}
	var output bytes.Buffer
	for rows.Next() {
		var row []byte
		var bad bool
		if err := rows.Scan(&row, &bad); err != nil {
			rows.Close()
			return 0, 0, err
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
		return 0, 0, err
	}
	rows.Close()
	return completed, failed, storeQueueFile(ctx, tx, b.key, id, b.publicID+"_output.jsonl", "batch_output", output.Bytes(), nil)
}
