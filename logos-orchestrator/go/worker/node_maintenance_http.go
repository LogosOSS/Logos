package worker

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"logos.local/orchestrator/identity"
)

type nodeMaintenanceStore interface {
	NodeBusy(context.Context, int64) (string, error)
	MaintenanceHolders(context.Context) (map[string][]map[string]any, error)
}

func (p Postgres) NodeBusy(ctx context.Context, id int64) (string, error) {
	var reason string
	e := p.DB.QueryRowContext(ctx, `SELECT CASE
 WHEN EXISTS(SELECT 1 FROM maintenance_benchmark WHERE provider_id=$1)
 OR EXISTS(SELECT 1 FROM nightly_benchmarks WHERE recovery->>'provider_id'=CAST($1 AS text)) THEN 'benchmark_reserved'
 WHEN EXISTS(SELECT 1 FROM maintenance_calibration WHERE provider_id=$1) THEN 'calibration_claimed'
 ELSE '' END`, id).Scan(&reason)
	return reason, e
}

var deploymentID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var deploymentTag = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)

type maintenanceRequest struct {
	Shared     *string  `json:"shared_key"`
	Admin      *string  `json:"logos_key"`
	Provider   int64    `json:"provider_id"`
	Deployment string   `json:"deployment_id"`
	Tag        string   `json:"tag"`
	Outcome    string   `json:"outcome"`
	Failure    *string  `json:"failure"`
	Message    string   `json:"message"`
	Requester  string   `json:"requested_by"`
	Drained    *int     `json:"drained_requests"`
	Seconds    *int     `json:"drain_seconds"`
	Models     []string `json:"sole_replica_models"`
}

func (x maintenanceRequest) validReport() bool {
	if !deploymentTag.MatchString(x.Tag) || utf8.RuneCountInString(x.Message) > 2000 || utf8.RuneCountInString(x.Requester) > 300 || len(x.Models) > 50 || x.Failure != nil && utf8.RuneCountInString(*x.Failure) > 40 || x.Drained != nil && *x.Drained < 0 || x.Seconds != nil && *x.Seconds < 0 {
		return false
	}
	switch x.Outcome {
	case "succeeded", "unchanged", "rolled_back", "failed":
		return true
	}
	return false
}
func (a *API) maintenanceRoutes(m *http.ServeMux) {
	const path = nodePath + "node-maintenance/"
	for _, op := range []string{"cordon", "status", "release", "report", "admin/status", "admin/release"} {
		m.HandleFunc("POST "+path+op, func(w http.ResponseWriter, r *http.Request) { a.maintenanceHandler(w, r, op) })
	}
	m.HandleFunc("POST /internal/maintenance/node/release", func(w http.ResponseWriter, r *http.Request) {
		if identity.AuthorizeInternal(w, r, os.Getenv("LOGOS_INTERNAL_SECRET"), "Internal maintenance endpoint disabled") {
			a.maintenanceHandler(w, r, "internal-release")
		}
	})
	m.HandleFunc("GET /internal/maintenance/status", a.maintenanceHolders)
}
func (a *API) maintenanceHandler(w http.ResponseWriter, r *http.Request, op string) {
	var body maintenanceRequest
	if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&body); e != nil {
		writeJSON(w, 422, map[string]any{"detail": "Invalid maintenance request"})
		return
	}
	admin := strings.HasPrefix(op, "admin/")
	internal := op == "internal-release"
	if op != "admin/status" && !deploymentID.MatchString(body.Deployment) || admin && body.Admin == nil || !admin && !internal && body.Shared == nil || (op == "admin/release" || internal) && body.Provider <= 0 || op == "report" && !body.validReport() {
		writeJSON(w, 422, map[string]string{"detail": "Invalid maintenance request"})
		return
	}
	if admin || internal {
		if admin && !a.requireAdmin(w, r, *body.Admin) {
			return
		}
		if op == "admin/status" {
			writeJSON(w, 200, map[string]any{"node_maintenance": a.Registry.maintenanceStatus()})
			return
		}
		code, result := a.Registry.maintenanceOp(body.Provider, body.Deployment, "admin-release", "")
		writeJSON(w, code, result)
		return
	}
	if !a.secure(r, false) {
		writeJSON(w, 400, map[string]string{"detail": "TLS required"})
		return
	}
	id, e := a.Identities.Provider(r.Context(), *body.Shared)
	if e != nil {
		if e == sql.ErrNoRows {
			writeJSON(w, 404, map[string]string{"detail": "Provider not found for this API key"})
		} else {
			writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		}
		return
	}
	if op == "report" {
		name, ok := a.Registry.acceptDeploymentReport(id.Provider, body.Deployment)
		if !ok {
			writeJSON(w, 200, map[string]string{"status": "dropped"})
			return
		}
		if !deliverDeployment(r.Context(), id.Provider, name, body) {
			writeJSON(w, 503, map[string]string{"detail": "The notification could not be delivered"})
			return
		}
		writeJSON(w, 200, map[string]string{"status": "accepted"})
		return
	}
	busy := ""
	if op == "cordon" {
		if result, ok := a.Registry.renewHeld(id.Provider, body.Deployment); ok {
			writeJSON(w, 200, result)
			return
		}
		store, ok := a.Identities.(nodeMaintenanceStore)
		if ok {
			busy, e = store.NodeBusy(r.Context(), id.Provider)
			if e != nil {
				busy = "maintenance_state_unknown"
			}
		} else {
			busy = "maintenance_state_unknown"
		}
	}
	code, result := a.Registry.maintenanceOp(id.Provider, body.Deployment, op, busy)
	writeJSON(w, code, result)
}

var ciRun = regexp.MustCompile(`/runs/([0-9]+)`)
var sentenceBreak = regexp.MustCompile(`[.!?]\s|\n`)

func limited(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
func notificationBody(name string, x maintenanceRequest) map[string]any {
	kind, title := "deployment", ""
	drained, models, requester := "", "", strings.TrimSpace(x.Requester)
	if m := ciRun.FindStringSubmatch(requester); len(m) > 0 {
		requester = "run " + m[1]
	} else {
		requester = limited(requester, 60)
	}
	switch x.Outcome {
	case "succeeded":
		title = name + " now runs " + x.Tag
	case "unchanged":
		title = name + " already runs " + x.Tag
	case "rolled_back":
		title = name + " was rolled back after deploying " + x.Tag
	default:
		if x.Failure != nil && *x.Failure == "rollback_failed" {
			title = name + " needs manual action: deploying " + x.Tag + " and its rollback failed"
		} else {
			title = "Deploying " + x.Tag + " on " + name + " failed"
		}
	}
	var lines []string
	if x.Outcome == "failed" || x.Outcome == "rolled_back" {
		kind = "deployment_failed"
		reason := strings.TrimSpace(x.Message)
		if i := sentenceBreak.FindStringIndex(reason); i != nil {
			end := i[0]
			if reason[end] != '\n' {
				end++
			}
			reason = reason[:end]
		}
		if utf8.RuneCountInString(reason) > 100 {
			reason = strings.TrimRight(limited(reason, 99), " ") + "…"
		}
		lines = []string{reason, requester}
	} else {
		if x.Drained != nil && x.Seconds != nil {
			n := *x.Drained
			drained = fmt.Sprintf("%d requests were running; drained in %d s.", n, *x.Seconds)
			if n == 0 {
				drained = fmt.Sprintf("No requests were running; drained in %d s.", *x.Seconds)
			} else if n == 1 {
				drained = fmt.Sprintf("1 request was running; drained in %d s.", *x.Seconds)
			}
		}
		if len(x.Models) == 1 {
			models = "1 model had no other node"
		} else if len(x.Models) > 1 {
			models = fmt.Sprintf("%d models had no other node", len(x.Models))
		}
		if models != "" && requester != "" {
			models += " · "
		}
		lines = []string{drained, models + requester}
	}
	var text []string
	for _, line := range lines {
		if line != "" {
			text = append(text, line)
		}
	}
	var body any
	if len(text) > 0 {
		body = strings.Join(text, "\n")
	}
	if x.Models == nil {
		x.Models = []string{}
	}
	return map[string]any{"type": kind, "title": limited(title, 255), "body": body, "targets": []map[string]string{{"kind": "role", "role": "logos_admin"}}, "actor_user_id": nil, "payload": map[string]any{"node": name, "deployment_id": x.Deployment, "tag": x.Tag, "outcome": x.Outcome, "failure": x.Failure, "message": x.Message, "drained_requests": x.Drained, "drain_seconds": x.Seconds, "sole_replica_models": x.Models, "requested_by": x.Requester}}
}
func deliverDeployment(ctx context.Context, id int64, name string, x maintenanceRequest) bool {
	address, secret := strings.TrimRight(os.Getenv("LOGOS_WEBSERVICE_URL"), "/"), os.Getenv("LOGOS_INTERNAL_SECRET")
	if address == "" || secret == "" {
		return false
	}
	body, e := json.Marshal(notificationBody(name, x))
	if e != nil {
		return false
	}
	deadline, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, e := http.NewRequestWithContext(deadline, http.MethodPost, address+"/internal/notifications", bytes.NewReader(body))
	if e != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "deployment:"+strconv.FormatInt(id, 10)+":"+x.Deployment)
	req.Header.Set("Authorization", "Bearer "+secret)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, e := client.Do(req)
	if e != nil {
		return false
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	return res.StatusCode >= 200 && res.StatusCode < 300
}

const maintenanceHolderSQL = `SELECT COALESCE((SELECT json_agg(q) FROM (SELECT c.*, EXTRACT(EPOCH FROM now() - c.created_at) AS age_s, p.name AS provider_name FROM maintenance_calibration c LEFT JOIN providers p ON p.id = c.provider_id ORDER BY c.provider_id)q),'[]'),
COALESCE((SELECT json_agg(q) FROM (SELECT COALESCE(j.id, b.job_id) AS job_id, j.status, COALESCE(b.created_at, j.created_at) AS since, EXTRACT(EPOCH FROM now() - COALESCE(b.created_at, j.created_at)) AS age_s, COALESCE(b.provider_id, (j.request_payload->>'provider_id')::integer) AS provider_id, COALESCE(p.name, j.request_payload->>'provider_name') AS provider_name, j.request_payload->>'model_name' AS model_name, COALESCE(j.request_payload->>'nightly', 'false') = 'true' AS nightly FROM (SELECT * FROM jobs WHERE environment = 'model-provider-benchmark' AND (status IN ('pending', 'running') OR id IN (SELECT job_id FROM maintenance_benchmark))) AS j FULL OUTER JOIN maintenance_benchmark AS b ON b.job_id = j.id LEFT JOIN providers p ON p.id = COALESCE(b.provider_id, (j.request_payload->>'provider_id')::integer) ORDER BY since, job_id)q),'[]'),
COALESCE((SELECT json_agg(q) FROM (SELECT n.model_provider_id, n.status, n.updated_at AS since, EXTRACT(EPOCH FROM now() - n.updated_at) AS age_s, COALESCE(mp.provider_id, (n.recovery->>'provider_id')::integer) AS provider_id, p.name AS provider_name, COALESCE(m.name, n.recovery->>'model') AS model_name FROM nightly_benchmarks n LEFT JOIN model_provider mp ON mp.id = n.model_provider_id LEFT JOIN providers p ON p.id = mp.provider_id LEFT JOIN models m ON m.id = mp.model_id WHERE n.recovery IS NOT NULL ORDER BY n.model_provider_id)q),'[]')`

func (p Postgres) MaintenanceHolders(ctx context.Context) (map[string][]map[string]any, error) {
	var cal, bench, rec []byte
	e := p.DB.QueryRowContext(ctx, maintenanceHolderSQL).Scan(&cal, &bench, &rec)
	if e != nil {
		return nil, e
	}
	groups := map[string][]map[string]any{}
	for k, b := range map[string][]byte{"calibrations": cal, "benchmarks": bench, "recoveries": rec} {
		var rows []map[string]any
		if e := json.Unmarshal(b, &rows); e != nil {
			return nil, e
		}
		for _, r := range rows {
			if age, ok := r["age_s"].(float64); ok {
				r["age_s"] = int64(age)
			}
		}
		groups[k] = rows
	}
	return groups, nil
}
func (a *API) maintenanceHolders(w http.ResponseWriter, r *http.Request) {
	if !identity.AuthorizeInternal(w, r, os.Getenv("LOGOS_INTERNAL_SECRET"), "Internal maintenance endpoint disabled") {
		return
	}
	store, ok := a.Identities.(nodeMaintenanceStore)
	if !ok {
		writeJSON(w, 503, map[string]string{"detail": "Maintenance coordination is unavailable"})
		return
	}
	groups, e := store.MaintenanceHolders(r.Context())
	if e != nil {
		writeJSON(w, 503, map[string]string{"detail": "Maintenance coordination is unavailable"})
		return
	}
	claimed := map[int64]bool{}
	registry := a.Registry
	registry.mu.Lock()
	state := func(row map[string]any, id int64) {
		s, e := registry.active(id)
		row["online"] = e == nil
		row["calibrating"] = s != nil && s.calibrating
		row["status_supported"] = s != nil && s.actions["get_calibration_status"]
		if row["provider_name"] == nil && s != nil {
			row["provider_name"] = s.Worker
		}
	}
	for _, r := range groups["calibrations"] {
		id, _ := r["provider_id"].(float64)
		claimed[int64(id)] = true
		r["claim_token"] = r["token"]
		r["since"] = r["created_at"]
		delete(r, "token")
		delete(r, "created_at")
		state(r, int64(id))
	}
	for id, s := range registry.sessions {
		if !claimed[id] && s.calibrating {
			r := map[string]any{"provider_id": id, "provider_name": nil, "claim_token": nil, "automatic": nil, "confirmed": nil, "since": nil, "age_s": nil}
			state(r, id)
			groups["calibrations"] = append(groups["calibrations"], r)
		}
	}
	registry.mu.Unlock()
	limit := 1
	if raw := strings.TrimSpace(os.Getenv("LOGOS_MAINTENANCE_MAX_NODES")); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 1 {
			writeJSON(w, 503, map[string]string{"detail": "LOGOS_MAINTENANCE_MAX_NODES must be a positive integer"})
			return
		}
		limit = n
	}
	writeJSON(w, 200, map[string]any{"limit": limit, "free": len(groups["calibrations"])+len(groups["benchmarks"])+len(groups["recoveries"]) == 0, "calibrations": groups["calibrations"], "benchmarks": groups["benchmarks"], "recoveries": groups["recoveries"], "node_maintenance": registry.maintenanceStatus()})
}
