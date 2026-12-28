package worker

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"time"
)

var errRestoreUnavailable = errors.New("locked lane restore record unavailable")

// Keep an unload attempt in every applicable restore record across a restart.
// A refusal removes just that attempt. Older records stored a single timestamp.
func (p Postgres) MarkUnload(ctx context.Context, id int64, lane string, stamp float64, add bool) error {
	tx, e := p.DB.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	rs, e := tx.QueryContext(ctx, `SELECT lane_id,coalesce(restore_lanes,'{}'::jsonb) FROM lane_locks WHERE provider_id=$1 AND locked AND (lane_id IN ('*',$2) OR restore_lanes ? $2) ORDER BY lane_id FOR UPDATE`, id, lane)
	if e != nil {
		return e
	}
	changes := map[string]string{}
	for rs.Next() {
		var lockID string
		var raw []byte
		if e = rs.Scan(&lockID, &raw); e != nil {
			rs.Close()
			return e
		}
		var doc map[string]map[string]any
		if e = json.Unmarshal(raw, &doc); e != nil {
			rs.Close()
			return e
		}
		entry := doc[lane]
		if entry == nil {
			entry = map[string]any{}
		}
		var attempts []float64
		switch v := entry["unloading"].(type) {
		case float64:
			attempts = []float64{v}
		case []any:
			for _, val := range v {
				if n, ok := val.(float64); ok {
					attempts = append(attempts, n)
				}
			}
		}
		if add {
			if slices.Contains(attempts, stamp) {
				continue
			}
			attempts = append(attempts, stamp)
		} else {
			if !slices.Contains(attempts, stamp) {
				continue
			}
			attempts = slices.DeleteFunc(attempts, func(n float64) bool { return n == stamp })
		}
		if len(attempts) > 0 {
			entry["unloading"] = attempts
		} else {
			delete(entry, "unloading")
		}
		if len(entry) > 0 {
			doc[lane] = entry
		} else {
			delete(doc, lane)
		}
		encoded, e := json.Marshal(doc)
		if e != nil {
			rs.Close()
			return e
		}
		changes[lockID] = string(encoded)
	}
	if e = rs.Err(); e != nil {
		rs.Close()
		return e
	}
	rs.Close()
	for lockID, doc := range changes {
		if _, e = tx.ExecContext(ctx, `UPDATE lane_locks SET restore_lanes=$3::jsonb WHERE provider_id=$1 AND lane_id=$2`, id, lockID, doc); e != nil {
			return e
		}
	}
	return tx.Commit()
}

// The response may arrive after the servlet deadline. Keep listening on the
// original socket so a late refusal can make a pinned lane restorable again.
func (o Operations) unload(ctx context.Context, s *session, lane string, allow func() bool) (Frame, error) {
	return o.unloadExpected(ctx, s, lane, "", allow)
}
func (o Operations) unloadExpected(ctx context.Context, s *session, lane, expected string, allow func() bool) (Frame, error) {
	params := map[string]any{"lane_id": lane}
	if expected != "" {
		params["expected_model"] = expected
	}
	return o.sendUnload(ctx, s, lane, "delete_lane", params, func() bool {
		// A committed catalog deletion supersedes even a stale reservation.
		// The worker verifies the model again before stopping the lane.
		if expected != "" {
			return s.deletedModels[expected]
		}
		return !o.Registry.benchmarkLaneHeld(s, lane) && (allow == nil || allow())
	})
}

func (o Operations) sendUnload(ctx context.Context, s *session, lane, action string, params map[string]any, allow func() bool) (Frame, error) {
	r := o.Registry
	r.mu.Lock()
	stamp := max(time.Now().UnixMicro(), r.unloadStamp+1)
	r.unloadStamp = stamp
	r.mu.Unlock()
	attempt := float64(stamp) / 1e6
	if e := o.Store.MarkUnload(ctx, s.Provider, lane, attempt, true); e != nil {
		return Frame{}, errors.Join(errRestoreUnavailable, e)
	}
	type outcome struct {
		frame Frame
		err   error
	}
	finished := make(chan outcome, 1)
	go func() {
		bg, stop := context.WithTimeout(s.life, 30*time.Minute)
		defer stop()
		frame, writing, err := r.issueUnload(ctx, bg, s, action, params, allow)
		if !writing || err == nil && !frame.Success {
			for {
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				e := o.Store.MarkUnload(writeCtx, s.Provider, lane, attempt, false)
				cancel()
				if e == nil {
					break
				}
				log.Printf("worker %d could not settle refused unload of %s: %v", s.Provider, lane, e)
				select {
				case <-bg.Done():
					finished <- outcome{frame, errors.Join(err, e)}
					return
				case <-time.After(time.Second):
				}
			}
		}
		finished <- outcome{frame, err}
	}()
	select {
	case x := <-finished:
		return x.frame, x.err
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	}
}

// Recheck the target after acquiring the socket writer. Once a write
// starts only the worker's response can establish a definite refusal.
func (r *Registry) issueUnload(ctx, replyCtx context.Context, s *session, action string, params map[string]any, allow func() bool) (Frame, bool, error) {
	writing := false
	hooks := commandHooks{
		allow: func() bool { return ctx.Err() == nil && allow() },
		beforeWrite: func() error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if err := ctx.Err(); err != nil {
				return err
			}
			current, err := r.active(s.Provider)
			if err != nil {
				return err
			}
			if current != s {
				return ErrOffline
			}
			if s.wouldLoadDeletedModel(action, params) || !allow() {
				return errColdSuperseded
			}
			// A failed write may have reached the worker.
			writing = true
			return nil
		},
	}
	frame, err := r.issueCommand(ctx, replyCtx, s.Provider, action, params, s, hooks)
	return frame, writing, err
}
