package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
)

type secRoute struct {
	pattern, method, action string
	status                  int
	intake                  bool
	limit                   int64
}

var securityRoutes = []secRoute{
	{"/security/fleet/notes", "GET", "notes", 200, false, 0},
	{"/security/fleet/notes", "POST", "createNote", 201, false, 0},
	{"/security/fleet/notes/{id}", "PUT", "updateNote", 200, false, 0},
	{"/security/fleet/notes/{id}", "DELETE", "deleteNote", 200, false, 0},
	{"/security", "GET", "overview", 200, false, 0},
	{"/security/repositories", "POST", "enroll", 201, false, 0},
	{"/security/incidents", "POST", "incident", 201, false, 0},
	{"/security/assessments/{id}/events", "GET", "history", 200, false, 0},
	{"/security/assessments/{id}/actions", "POST", "act", 200, false, 0},
	{"/security/scans/trivy", "POST", "scan", 200, true, 64 << 20},
	{"/security/inventory", "POST", "inventory", 200, true, 8 << 20},
	{"/security/fleet", "GET", "fleet", 200, false, 0},
	{"/security/fleet/summary", "GET", "summary", 200, true, 0},
	{"/security/fleet/hosts/{key}", "GET", "host", 200, false, 0},
	{"/security/fleet/assessments/{id}/answers", "POST", "answer", 200, false, 0},
	{"/security/fleet/assessments/{id}/override", "POST", "override", 200, false, 0},
	{"/security/fleet/assessments/{id}/override", "DELETE", "clearOverride", 200, false, 0},
	{"/security/fleet/assessments/{id}/events", "GET", "fleetHistory", 200, false, 0},
}

func (r secRoute) matches(path string) (string, bool) {
	prefix, part, ok := strings.Cut(r.pattern, "{")
	if !ok {
		return "", path == r.pattern
	}
	_, suffix, _ := strings.Cut(part, "}")
	value, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", false
	}
	value, ok = strings.CutSuffix(value, suffix)
	return value, ok && value != "" && !strings.Contains(value, "/")
}
func (a *agentAPI) securityPrincipal(w http.ResponseWriter, r *http.Request, intake bool) (principal, bool) {
	key := ""
	if intake {
		key = strings.TrimSpace(r.Header.Get("logos_key"))
		if key == "" {
			key = strings.TrimSpace(r.Header.Get("logos-key"))
		}
	}
	if key == "" {
		return a.requireOperator(w, r)
	}
	team, err := strconv.ParseInt(os.Getenv("LOGOS_AGENT_SECURITY_INGEST_TEAM_ID"), 10, 64)
	if err != nil {
		reject(w, 401, "Security intake is not enabled")
		return principal{}, false
	}
	id, owner, err := a.store.securityKey(r.Context(), key)
	switch {
	case err != nil:
		reject(w, 503, "Logos authorization unavailable")
	case owner == nil:
		reject(w, 401, "Invalid key")
	case *owner != team:
		reject(w, 403, "Key is not authorised for security intake")
	default:
		name := "key:" + strconv.FormatInt(id, 10)
		return principal{name, name}, true
	}
	return principal{}, false
}
func (a *agentAPI) securityRoutes(w http.ResponseWriter, r *http.Request) {
	var allow []string
	for _, route := range securityRoutes {
		param, ok := route.matches(r.URL.Path)
		if !ok {
			continue
		}
		allow = append(allow, route.method)
		if route.method != r.Method {
			continue
		}
		if route.limit > 0 {
			if r.ContentLength < 0 || r.ContentLength == 0 && r.Header.Get("Content-Length") == "" {
				reject(w, 411, "A valid Content-Length is required")
				return
			}
			if r.ContentLength > route.limit {
				reject(w, 413, fmt.Sprintf("Request body exceeds %d bytes", route.limit))
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, route.limit)
		}
		p, ok := a.securityPrincipal(w, r, route.intake)
		if !ok {
			return
		}
		req := securityInput{action: route.action, by: p.name}
		if route.action == "host" {
			req.key = strings.ToLower(strings.TrimSpace(param))
		} else if param != "" {
			var e error
			req.id, e = strconv.ParseInt(param, 10, 64)
			if e != nil {
				reject(w, 422, "Invalid assessment id")
				return
			}
		}
		if secRules[route.action] != nil {
			var raw any
			dec := json.NewDecoder(r.Body)
			dec.UseNumber()
			e := dec.Decode(&raw)
			if e == nil {
				if dec.Decode(new(any)) != io.EOF {
					e = errors.New("invalid request body")
				}
			}
			if e == nil {
				req.body, e = secValidate(req.action, raw)
			}
			if e != nil {
				var limited *http.MaxBytesError
				if errors.As(e, &limited) {
					reject(w, 413, fmt.Sprintf("Request body exceeds %d bytes", route.limit))
				} else {
					reject(w, 422, e.Error())
				}
				return
			}
		}
		if req.action == "fleet" || req.action == "summary" {
			if d, ok := a.store.(database); ok {
				var err error
				req.fleetPlan, err = a.fleetPlans.get(r.Context(), d.DB)
				if err != nil {
					reject(w, 500, "Security data store unavailable")
					return
				}
			}
		}
		answer, err := a.store.securityRequest(r.Context(), req)
		if err != nil {
			var domain secError
			if errors.As(err, &domain) {
				reject(w, domain.status, domain.detail)
			} else {
				log.Print("Security data store request failed")
				reject(w, 500, "Security data store unavailable")
			}
			return
		}
		if route.action == "overview" {
			m := secObj(answer)
			if m != nil {
				m["enabled"] = secEnabled("LOGOS_AGENT_SECURITY_ENABLED")
				m["feeds_enabled"] = secEnabled("LOGOS_AGENT_SECURITY_FEEDS_ENABLED")
				a.securityState.mu.Lock()
				msg := a.securityState.lastError
				a.securityState.mu.Unlock()
				m["poll_error"] = msg
			}
		}
		if route.action == "host" {
			writeHostDetail(w, r, answer)
			return
		}
		respond(w, route.status, answer)
		return
	}
	if len(allow) > 0 {
		w.Header().Set("Allow", strings.Join(allow, ", "))
		reject(w, 405, "Method Not Allowed")
		return
	}
	reject(w, 404, "Not Found")
}

func (d database) securityRequest(ctx context.Context, r securityInput) (any, error) {
	// Overview pages use one read-only statement apiece.
	if r.action == "overview" || r.action == "fleet" || r.action == "summary" {
		s := &secTransaction{ctx: ctx, tx: d.DB, fleetPlan: r.fleetPlan}
		var v any
		if r.action == "overview" {
			v = s.incidentOverview()
		} else {
			v = s.fleetView(r)
		}
		return v, s.err
	}
	result, err := d.secDo(ctx, func(s *secTransaction) any {
		switch r.action {

		case "notes", "createNote", "updateNote", "deleteNote":
			return s.notes(r)
		case "enroll":
			row := s.one(sqlEnrollRepository, secMerge(r.body, secMap{"by": r.by}))
			if row == nil {
				s.fail(409, "Repository is already monitored")
			}
			return row
		case "incident":
			return s.incident(r.body, r.by, secMap{}, true)
		case "history":
			return s.rows(sqlIncidentHistory, secMap{"id": r.id})
		case "act":
			return s.assessmentAction(r)
		case "inventory":
			return s.inventory(r.body)
		case "scan":
			return s.scan(r)
		case "host":
			return s.fleetView(r)
		case "answer", "override", "clearOverride", "fleetHistory":
			return s.fleetAction(r)
		default:
			s.fail(404, "Not Found")
			return nil
		}
	})
	if r.action == "answer" && err == nil {
		_, err = d.secDo(ctx, func(s *secTransaction) any { return s.syncPairs() })
	}
	if err == nil && (r.action == "createNote" || r.action == "updateNote" || r.action == "deleteNote") {
		if _, resyncErr := d.secDo(ctx, func(s *secTransaction) any { return s.syncPairs() }); resyncErr != nil {
			log.Print("Could not apply changed standing facts; the next security poll applies them")
		}
	}
	return result, err
}

func acceptsGzip(encodings string) bool {
	for _, option := range strings.Split(strings.ToLower(encodings), ",") {
		coding, weight, given := strings.Cut(option, ";")
		if strings.TrimSpace(coding) != "gzip" {
			continue
		}
		if !given {
			return true
		}
		q, err := strconv.ParseFloat(strings.TrimPrefix(strings.TrimSpace(weight), "q="), 64)
		return err == nil && q > 0 && q <= 1
	}
	return false
}

func writeHostDetail(w http.ResponseWriter, r *http.Request, detail any) {
	body, err := json.Marshal(detail)
	if err != nil {
		reject(w, 500, "Invalid host detail")
		return
	}
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Set("Content-Type", "application/json")
	if len(body) >= 64<<10 && acceptsGzip(strings.Join(r.Header.Values("Accept-Encoding"), ",")) {
		w.Header().Set("Content-Encoding", "gzip")
		out, _ := gzip.NewWriterLevel(w, 4)
		defer out.Close()
		_, _ = out.Write(body)
		return
	}
	_, _ = w.Write(body)
}
