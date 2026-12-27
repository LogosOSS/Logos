package nightly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"logos.local/orchestrator/internal/pythonjson"
)

func (w window) bounds(now time.Time) (time.Time, time.Time, error) {
	loc, err := time.LoadLocation(w.Timezone)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	day := now.In(loc).Format(time.DateOnly)
	at := func(clock string) (time.Time, error) {
		return time.ParseInLocation("2006-01-02 15:04", day+" "+clock, loc)
	}
	start, err := at(w.Start)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	end, err := at(w.End)
	return start, end, err
}
func (a *API) canStart(ctx context.Context, now time.Time) (bool, error) {
	w, err := a.readWindow(ctx)
	if err != nil {
		return false, err
	}
	start, end, err := w.bounds(now)
	return !now.Before(start) && now.Before(end), err
}

const sourceRequestCount = 100

func sourceUsername() string {
	if v, ok := os.LookupEnv("LOGOS_AUTOMATIC_BENCHMARK_REQUEST_USERNAME"); ok {
		return strings.TrimSpace(v)
	}
	return strings.TrimSpace(os.Getenv("LOGOS_NIGHTLY_REQUEST_USERNAME"))
}

type source struct {
	Day      string
	User     string
	Owner    sql.NullInt64
	Cutoff   time.Time
	Problem  sql.NullString
	Requests []data
}

func (a *API) freeze(ctx context.Context, now time.Time, withRequests bool) (source, error) {
	var s source
	s.User = sourceUsername()
	if s.User == "" {
		return s, nil
	}
	defaults, e := defaults()
	if e != nil {
		return s, e
	}
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return s, e
	}
	defer tx.Rollback()
	var start, end sql.NullString
	if e = tx.QueryRowContext(ctx, `SELECT to_char(window_start,'HH24:MI'),to_char(window_end,'HH24:MI') FROM maintenance_window WHERE singleton FOR SHARE`).Scan(&start, &end); e != nil {
		return s, e
	}
	w := defaults
	if start.Valid {
		w, e = validate(start.String, end.String, w.Timezone)
		if e != nil {
			return s, e
		}
	}
	cutoff, finish, e := w.bounds(now)
	if e != nil || now.Before(cutoff) || !now.Before(finish) {
		return s, e
	}
	var enabled bool
	if e = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT FROM nightly_benchmarks WHERE enabled)").Scan(&enabled); e != nil || !enabled {
		return s, e
	}
	s.Cutoff = now
	s.Day = cutoff.Format(time.DateOnly)
	if _, e = tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "nightly-source:"+s.Day+":"+s.User); e != nil {
		return s, e
	}
	selectFields := "user_id,cutoff,error,NULL::jsonb"
	if withRequests {
		selectFields = "user_id,cutoff,error,requests"
	}
	var existing []byte
	e = tx.QueryRowContext(ctx, "SELECT "+selectFields+" FROM automatic_benchmark_request_sources WHERE day=$1::date AND username=$2", s.Day, s.User).Scan(&s.Owner, &s.Cutoff, &s.Problem, &existing)
	if e == nil {
		if existing != nil {
			e = decode(existing, &s.Requests)
		}
		return s, e
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return s, e
	}
	e = tx.QueryRowContext(ctx, "SELECT CASE WHEN count(*)=1 THEN min(id) END FROM users WHERE username=$1", s.User).Scan(&s.Owner)
	if e != nil {
		return s, e
	}
	var batch []byte
	if !s.Owner.Valid {
		s.Problem = sql.NullString{String: "The configured source username must resolve to exactly one user", Valid: true}
	} else {
		rows, e := tx.QueryContext(ctx, `WITH recent AS (
            SELECT id FROM log_entry WHERE user_id=$1 AND privacy_level='FULL' AND result_status='success'
            AND input_payload IS NOT NULL AND environment IS DISTINCT FROM 'model-provider-benchmark'
            AND timestamp_request<=$2 AND timestamp_response<=$2 ORDER BY timestamp_request DESC,id DESC LIMIT 2000
        ), sample AS (SELECT id FROM recent ORDER BY random() LIMIT $3)
        SELECT l.id,l.input_payload FROM sample JOIN log_entry l USING(id) ORDER BY l.timestamp_request DESC,l.id DESC`, s.Owner.Int64, s.Cutoff, sourceRequestCount)
		if e != nil {
			return s, e
		}
		count := 0
		for rows.Next() {
			var id int64
			var raw []byte
			if e = rows.Scan(&id, &raw); e != nil {
				rows.Close()
				return s, e
			}
			count++
			if s.Problem.Valid {
				continue
			}
			body, op, e := input(raw, true)
			if e != nil {
				s.Problem = sql.NullString{String: e.Error(), Valid: true}
				continue
			}
			s.Requests = append(s.Requests, data{"source_log_id": id, "body": body, "operation": op})
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return s, e
		}
		if count != sourceRequestCount {
			s.Problem = sql.NullString{Valid: true, String: fmt.Sprintf("Only %d of %d successful FULL requests exist before the nightly cutoff", count, sourceRequestCount)}
		}
		if !s.Problem.Valid {
			raw, e := json.Marshal(s.Requests)
			if e != nil {
				return s, e
			}
			encoded, e := pythonjson.Format(raw, true)
			if e != nil {
				return s, e
			}
			if len(encoded) > maxSnapshot {
				s.Problem = sql.NullString{Valid: true, String: "The nightly request selection exceeds 5 MB"}
			} else {
				batch = []byte(encoded)
			}
		}
	}
	if s.Problem.Valid {
		s.Requests = nil
	}
	var requestJSON any
	if batch != nil {
		requestJSON = string(batch)
	}
	if _, e = tx.ExecContext(ctx, `INSERT INTO automatic_benchmark_request_sources(day,username,user_id,cutoff,requests,error) VALUES($1::date,$2,$3,$4,$5::jsonb,$6)`, s.Day, s.User, s.Owner, s.Cutoff, requestJSON, s.Problem); e != nil {
		return s, e
	}
	return s, tx.Commit()
}
func (a *API) frozenFor(ctx context.Context, t target, now time.Time) (snapshot, data, error) {
	s, e := a.freeze(ctx, now, true)
	if e != nil {
		return snapshot{}, nil, e
	}
	if s.Problem.Valid {
		return snapshot{}, nil, bad(s.Problem.String)
	}
	if s.Requests == nil {
		return snapshot{}, nil, bad("The nightly request selection is unavailable")
	}
	label := []rune(fmt.Sprintf("Recent %d FULL requests · %s", len(s.Requests), s.User))
	if len(label) > 128 {
		label = label[:128]
	}
	meta, e := a.save(ctx, snapshot{Model: t.Model, ModelName: t.Name, Name: string(label), Provenance: "production"}, s.Requests)
	return meta, data{"username": s.User, "user_id": s.Owner.Int64, "cutoff": s.Cutoff.Format(time.RFC3339), "day": s.Day}, e
}
