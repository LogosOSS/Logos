package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/lib/pq"
)

type secMap = map[string]any
type secStore interface {
	securityKey(context.Context, string) (int64, *int64, error)
	securityRequest(context.Context, securityInput) (any, error)
}
type securityInput struct {
	fleetPlan       *sql.Stmt
	action, by, key string
	id              int64
	body            secMap
}
type secError struct {
	status int
	detail string
}

func (e secError) Error() string { return e.detail }

func (d database) securityKey(ctx context.Context, key string) (int64, *int64, error) {
	var id int64
	var team *int64
	err := d.QueryRowContext(ctx, "SELECT id,team_id FROM api_keys WHERE key_value=$1 AND is_active", key).Scan(&id, &team)
	if err == sql.ErrNoRows {
		return 0, nil, nil
	}
	return id, team, err
}

// Keep each intake, its watermark and its audit entries in the same transaction.
type secTransaction struct {
	fleetPlan *sql.Stmt
	ctx       context.Context
	tx        interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}
	err error
}
type secStatement struct {
	sql   string
	names []string
}

var secStatementCache sync.Map
var secBind = regexp.MustCompile(`::|:[a-zA-Z_][a-zA-Z0-9_]*`)

func securityStatement(query string) secStatement {
	if x, ok := secStatementCache.Load(query); ok {
		return x.(secStatement)
	}
	var names []string
	positions := map[string]string{}
	sql := secBind.ReplaceAllStringFunc(query, func(name string) string {
		if name == "::" {
			return name
		}
		name = name[1:]
		if n, ok := positions[name]; ok {
			return n
		}
		names = append(names, name)
		n := "$" + strconv.Itoa(len(names))
		positions[name] = n
		return n
	})
	result := secStatement{sql, names}
	secStatementCache.Store(query, result)
	return result
}
func (s *secTransaction) args(query string, values secMap) (string, []any) {
	st := securityStatement(query)
	args := make([]any, len(st.names))
	for i, k := range st.names {
		v, ok := values[k]
		if !ok {
			s.err = fmt.Errorf("missing security query parameter %s", k)
			return "", nil
		}
		args[i] = v
	}
	return st.sql, args
}
func (s *secTransaction) exec(q string, m secMap) int64 {
	if s.err != nil {
		return 0
	}
	q, args := s.args(q, m)
	if s.err != nil {
		return 0
	}
	var r sql.Result
	r, s.err = s.tx.ExecContext(s.ctx, q, args...)
	if s.err != nil {
		return 0
	}
	var n int64
	n, s.err = r.RowsAffected()
	return n
}
func (s *secTransaction) rows(q string, m secMap) []secMap {
	result := []secMap{}
	if s.err != nil {
		return result
	}
	usePlan := s.fleetPlan != nil && q == fleetSnapshotSQL
	q, args := s.args(q, m)
	if s.err != nil {
		return result
	}
	var rows *sql.Rows
	var err error
	if usePlan {
		rows, err = s.fleetPlan.QueryContext(s.ctx, args...)
	} else {
		rows, err = s.tx.QueryContext(s.ctx, q, args...)
	}
	if err != nil {
		s.err = err
		return result
	}
	defer rows.Close()
	cols, err := rows.ColumnTypes()
	if err != nil {
		s.err = err
		return result
	}
	vals := make([]any, len(cols))
	dest := make([]any, len(cols))
	for i := range vals {
		dest[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			s.err = err
			return result
		}
		record := secMap{}
		for i, col := range cols {
			v := vals[i]
			if raw, ok := v.([]byte); ok {
				switch col.DatabaseTypeName() {
				case "JSON", "JSONB":
					dec := json.NewDecoder(bytes.NewReader(raw))
					dec.UseNumber()
					if s.err = dec.Decode(&v); s.err != nil {
						return result
					}
				case "_TEXT", "_VARCHAR", "TEXT[]", "VARCHAR[]":
					var arr pq.StringArray
					if s.err = arr.Scan(raw); s.err != nil {
						return result
					}
					v = []string(arr)
				default:
					v = string(raw)
				}
			}
			record[col.Name()] = v
		}
		result = append(result, record)
	}
	s.err = rows.Err()
	return result
}
func (s *secTransaction) one(q string, m secMap) secMap {
	rows := s.rows(q, m)
	if len(rows) == 0 {
		return nil
	}
	return rows[0]
}
func (s *secTransaction) fail(code int, msg string) {
	if s.err == nil {
		s.err = secError{code, msg}
	}
}
func secJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
func secPick(m secMap, keys ...string) secMap {
	r := secMap{}
	for _, k := range keys {
		r[k] = m[k]
	}
	return r
}
func secMerge(m secMap, n secMap) secMap {
	r := secMap{}
	for k, v := range m {
		r[k] = v
	}
	for k, v := range n {
		r[k] = v
	}
	return r
}
func secString(x any) string { v, _ := x.(string); return v }
func secObj(x any) secMap    { v, _ := x.(map[string]any); return v }
func secList(x any) []any    { v, _ := x.([]any); return v }
func secStrings(x any) []string {
	if a, ok := x.([]string); ok {
		return a
	}
	a := []string{}
	for _, v := range secList(x) {
		a = append(a, secString(v))
	}
	return a
}
func secDocs(x any) []secMap {
	if rows, ok := x.([]secMap); ok {
		return append([]secMap(nil), rows...)
	}
	var a []secMap
	for _, v := range secList(x) {
		a = append(a, secObj(v))
	}
	return a
}
func secCO(x, fallback any) any {
	if x == nil {
		return fallback
	}
	return x
}
func secEnabled(name string) bool { return strings.TrimSpace(setting(name, "")) == "" || enabled(name) }
func (d database) secDo(ctx context.Context, fn func(*secTransaction) any) (any, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	s := &secTransaction{ctx: ctx, tx: tx}
	v := fn(s)
	if s.err != nil {
		return nil, s.err
	}
	return v, tx.Commit()
}
func (s *secTransaction) incident(body secMap, by string, data secMap, manual bool) secMap {
	values := secMerge(body, secMap{"by": by, "manual": manual, "upstream_repositories": secJSON(body["upstream_repositories"]), "source_data": secJSON(data)})
	for _, q := range []string{sqlUpsertIncident, sqlEnrichIncident, sqlFindIncident} {
		if row := s.one(q, values); row != nil {
			return row
		}
	}
	return nil
}

// Read all four collections at one PostgreSQL snapshot and in one round trip.
func (s *secTransaction) incidentOverview() secMap {
	return s.one(`SELECT
 COALESCE((SELECT json_agg(r ORDER BY r.repo_slug) FROM security_repositories r),'[]') AS repositories,
 COALESCE((SELECT json_agg(i) FROM (SELECT * FROM security_incidents ORDER BY updated_at DESC,id DESC LIMIT 500)i),'[]') AS incidents,
 COALESCE((SELECT json_agg(a) FROM (SELECT a.*,r.repo_slug,r.branch,ss.status AS session_status FROM security_assessments a JOIN security_repositories r ON r.id=a.repository_id LEFT JOIN agent_sessions ss ON ss.id=a.session_id WHERE a.incident_id IN (SELECT id FROM security_incidents ORDER BY updated_at DESC,id DESC LIMIT 500) ORDER BY a.id)a),'[]') AS assessments,
 COALESCE((SELECT json_agg(f ORDER BY f.name) FROM security_feed_state f),'[]') AS feeds`, nil)
}
func (s *secTransaction) assessmentAction(req securityInput) any {
	values := secMap{"id": req.id}
	r := s.one(sqlLockAssessment, values)
	if r == nil {
		s.fail(404, "Assessment not found")
		return nil
	}
	switch r["status"] {
	case "analyzing", "remediating", "pr_open":
		s.fail(409, "Wait for the current analysis or pull request to finish")
		return nil
	}
	status := "queued"
	rev := r["revision"]
	if req.body["action"] == "resolve" {
		status = "resolved"
		rev = s.one(sqlLockIncidentRevision, secMap{"id": r["incident_id"]})["revision"]
	}
	values["status"] = status
	values["revision"] = rev
	s.exec(sqlUpdateAssessmentState, values)
	s.event(false, req.id, status, req.by, secMap{"reason": req.body["reason"], "revision": rev})
	return secMap{"ok": true}
}
func (s *secTransaction) event(fleet bool, id any, status, by string, details secMap) {
	q := sqlRecordAssessmentEvent
	if fleet {
		q = sqlRecordFleetEvent
	}
	s.exec(q, secMap{"id": id, "status": status, "by": by, "detail": secJSON(details), "at": nil})
}

// The fleet dashboard and alerting summary share an expensive join tree. Cache only the
// PostgreSQL query plan, so both calls still see every committed inventory change.
type fleetReadPlan struct {
	mu   sync.Mutex
	stmt *sql.Stmt
}

func (p *fleetReadPlan) get(ctx context.Context, db *sql.DB) (*sql.Stmt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stmt != nil {
		return p.stmt, nil
	}
	s, e := db.PrepareContext(ctx, securityStatement(fleetSnapshotSQL).sql)
	if e == nil {
		p.stmt = s
	}
	return s, e
}
func (p *fleetReadPlan) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stmt != nil {
		p.stmt.Close()
		p.stmt = nil
	}
}
