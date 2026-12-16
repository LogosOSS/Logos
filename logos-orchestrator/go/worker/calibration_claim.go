package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"logos.local/orchestrator/maintenancelease"
)

type calibrationClaim struct {
	Provider                        int64
	Token                           string
	Automatic, Confirmed, PastGrace bool
}

func loadCalibrationClaims(ctx context.Context, c interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]calibrationClaim, error) {
	rows, e := c.QueryContext(ctx, `SELECT provider_id,token,automatic,confirmed,created_at<=now()-interval '20 minutes' FROM maintenance_calibration ORDER BY provider_id`)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []calibrationClaim
	for rows.Next() {
		var v calibrationClaim
		if e = rows.Scan(&v.Provider, &v.Token, &v.Automatic, &v.Confirmed, &v.PastGrace); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (r *Registry) sessionCalibration(id int64) (*session, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, e := r.active(id)
	if e != nil {
		return nil, false
	}
	return s, s.calibrating
}
func (r *Registry) confirmIdle(ctx context.Context, c *sql.Conn, claim calibrationClaim) (bool, error) {
	s, _ := r.sessionCalibration(claim.Provider)
	if s == nil {
		return false, ErrOffline
	}
	poll, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	reply, e := r.commandObserved(poll, claim.Provider, "get_calibration_status", nil, s, nil, nil)
	if e != nil {
		return false, e
	}
	var status struct {
		Calibrating *bool `json:"calibrating"`
	}
	if reply.Success {
		if e = json.Unmarshal(reply.Result, &status); e != nil || status.Calibrating == nil {
			return false, errors.New("worker returned no calibration state")
		}
		if *status.Calibrating {
			return false, nil
		}
	} else {
		if !strings.Contains(reply.Error, "Unsupported bridge command") {
			return false, commandRefused(reply.Error)
		}
		current, active := r.sessionCalibration(claim.Provider)
		if current != s || active {
			return false, nil
		}
	}
	return true, releaseCalibration(ctx, c, claim.Token)
}

type commandRefused string

func (e commandRefused) Error() string { return string(e) }
func releaseCalibration(ctx context.Context, c *sql.Conn, token string) error {
	_, e := c.ExecContext(ctx, "DELETE FROM maintenance_calibration WHERE token=$1", token)
	return e
}

func (r *Registry) ReconcileCalibration(ctx context.Context) error {
	if r.CalibrationDB == nil {
		return nil
	}
	complete := map[int64]bool{}
	_, err := maintenancelease.WithCluster(ctx, r.CalibrationDB, false, func(c *sql.Conn) error {
		claims, e := loadCalibrationClaims(ctx, c)
		if e != nil {
			return e
		}
		for _, claim := range claims {
			if !claim.Confirmed && !claim.PastGrace {
				continue
			}
			done, e := r.confirmIdle(ctx, c, claim)
			if e != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Printf("Calibration status for provider %d remains unconfirmed: %v", claim.Provider, e)
				continue
			}
			if done && claim.Confirmed {
				complete[claim.Provider] = true
			}
		}
		return nil
	})
	if len(complete) > 0 {
		r.calibrationTickMu.Lock()
		defer r.calibrationTickMu.Unlock()
		if r.calibrationWindow.attempted == nil {
			r.calibrationWindow.attempted = map[int64]bool{}
		}
		for id := range complete {
			r.calibrationWindow.attempted[id] = true
		}
	}
	return err
}

// The cluster lease excludes benchmarks and recovery. Concurrent manual starts share
// that lease and compete on the provider primary key.
func (r *Registry) claimCalibration(ctx context.Context, c *sql.Conn, claims []calibrationClaim, id int64, automatic bool, limit int) (string, error) {
	occupied := map[int64]bool{}
	for _, claim := range claims {
		occupied[claim.Provider] = true
	}
	for _, pid := range r.CalibratingProviders() {
		occupied[pid] = true
	}
	var blocked bool
	if e := c.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM nightly_benchmarks WHERE recovery IS NOT NULL)
   OR EXISTS(SELECT FROM maintenance_benchmark) OR EXISTS(SELECT FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running'))`).Scan(&blocked); e != nil {
		return "", e
	}
	if occupied[id] || automatic && len(occupied) >= max(1, limit) || blocked {
		return "", nil
	}
	token := randomID()
	res, e := c.ExecContext(ctx, "INSERT INTO maintenance_calibration(provider_id,token,automatic) VALUES ($1,$2,$3) ON CONFLICT(provider_id) DO NOTHING", id, token, automatic)
	if e != nil {
		return "", e
	}
	rows, e := res.RowsAffected()
	if e != nil {
		return "", e
	}
	if rows == 0 {
		return "", nil
	}
	return token, nil
}

func (r *Registry) calibrationCommand(ctx context.Context, id int64, action string, params map[string]any, s *session, allow func() bool, automatic bool, limit int) (Frame, error) {
	if r.CalibrationDB == nil {
		return r.commandObserved(ctx, id, action, params, s, allow, nil)
	}
	start := action == "start_calibration_session"
	var frame Frame
	held, err := maintenancelease.WithCluster(ctx, r.CalibrationDB, start && !automatic, func(c *sql.Conn) error {
		claims, e := loadCalibrationClaims(ctx, c)
		if e != nil {
			return e
		}
		if !start {
			frame, e = r.commandObserved(ctx, id, action, params, s, allow, nil)
			if e != nil || !frame.Success {
				return e
			}
			for _, claim := range claims {
				if claim.Provider == id {
					_, e = r.confirmIdle(ctx, c, claim)
					return e
				}
			}
			return nil
		}
		token, e := r.claimCalibration(ctx, c, claims, id, automatic, limit)
		if e != nil {
			return e
		}
		if token == "" {
			frame = Frame{Reason: "maintenance_busy", Error: "Calibration, benchmarks or recovery already own the maintenance slot"}
			return nil
		}
		sent := false
		if maintenancelease.Held(ctx, c, 0) {
			frame, e = r.commandObserved(ctx, id, action, params, s, allow, func() { sent = true })
		} else {
			e = errors.New("maintenance lock was lost before calibration dispatch")
		}
		// Uncertain delivery must keep its durable reservation after this caller goes away.
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		existing := strings.Contains(frame.Error, "calibration session already in progress")
		if e != nil && sent {
			return e
		}
		if !sent || !frame.Success && !existing {
			return errors.Join(e, releaseCalibration(final, c, token))
		}
		if _, e = c.ExecContext(final, "UPDATE maintenance_calibration SET confirmed=true WHERE token=$1", token); e != nil {
			return e
		}
		if existing {
			_, _ = r.confirmIdle(ctx, c, calibrationClaim{Provider: id, Token: token})
		}
		return nil
	})
	if !held && err == nil {
		return Frame{Reason: "maintenance_busy", Error: "Maintenance command is still in progress"}, nil
	}
	return frame, err
}

type claimReleaseError struct {
	code int
	msg  string
}

func (e claimReleaseError) Error() string { return e.msg }

func (r *Registry) releaseClaim(ctx context.Context, c *sql.Conn, id int64, token string) (bool, error) {
	claims, e := loadCalibrationClaims(ctx, c)
	if e != nil {
		return false, e
	}
	i := slices.IndexFunc(claims, func(v calibrationClaim) bool { return v.Provider == id && v.Token == token })
	if i < 0 {
		return false, claimReleaseError{404, "The calibration claim no longer exists"}
	}
	claim := claims[i]
	s, _ := r.sessionCalibration(id)
	if s != nil {
		if !claim.Confirmed && !claim.PastGrace {
			return false, claimReleaseError{409, "The calibration start may still be running. Try again later."}
		}
		stop, cancel := context.WithTimeout(ctx, 30*time.Second)
		f, commandErr := r.commandObserved(stop, id, "stop_calibration_session", nil, s, nil, nil)
		cancel()
		if commandErr == nil && f.Success {
			finished, e := r.confirmIdle(ctx, c, claim)
			if finished && e == nil {
				return false, nil
			}
			if e == nil {
				return false, claimReleaseError{409, "The worker still reports a calibration session"}
			}
			commandErr = e
		}
		connected, active := r.sessionCalibration(id)
		var rejected commandRefused
		if connected != nil && commandErr != nil && !errors.As(commandErr, &rejected) {
			return false, claimReleaseError{409, "The worker did not answer. Try again, or release the claim once it is offline."}
		}
		if active {
			return false, claimReleaseError{409, "The worker still reports a calibration session"}
		}
	}
	return true, releaseCalibration(ctx, c, token)
}

func (o Operations) releaseCalibrationClaim(w http.ResponseWriter, q *http.Request) {
	var in struct {
		Provider *int64  `json:"provider_id"`
		Token    *string `json:"claim_token"`
	}
	if !o.read(w, q, &in) {
		return
	}
	if in.Provider == nil || in.Token == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid calibration claim"})
		return
	}
	r := o.Registry
	if r.CalibrationDB == nil {
		writeJSON(w, 503, map[string]string{"detail": "Maintenance coordination is unavailable"})
		return
	}
	var forced bool
	held, e := maintenancelease.WithCluster(q.Context(), r.CalibrationDB, false, func(c *sql.Conn) error {
		var e error
		forced, e = r.releaseClaim(q.Context(), c, *in.Provider, *in.Token)
		return e
	})
	if !held && e == nil {
		e = claimReleaseError{409, "Maintenance command is still in progress"}
	}
	if e != nil {
		code := 503
		msg := "Maintenance coordination is unavailable"
		var specific claimReleaseError
		if errors.As(e, &specific) {
			code, msg = specific.code, specific.msg
		}
		writeJSON(w, code, map[string]string{"detail": msg})
		return
	}
	name := fmt.Sprint(*in.Provider)
	r.mu.Lock()
	if s := r.sessions[*in.Provider]; s != nil && s.Worker != "" {
		name = s.Worker
	}
	r.mu.Unlock()
	msg := "Calibration on " + name + " stopped and its claim released"
	if forced {
		msg = "Calibration claim on " + name + " released without confirmation from the worker"
		log.Printf("Operator released calibration claim %s for provider %d without worker confirmation", *in.Token, *in.Provider)
	}
	writeJSON(w, 200, map[string]any{"released": true, "forced": forced, "provider_id": *in.Provider, "message": msg})
}
