// Package nightly serves internal model benchmark operations used by the management service.
package nightly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/inference"
	"logos.local/orchestrator/worker"
)

type API struct {
	manualState
	Inference     *inference.API
	DatasetClient *http.Client
	DB            *sql.DB
	Registry      *worker.Registry
	Secret        string
	rotation      rotationState
}

const base = "/internal/model_benchmarks/nightly/"

func (a *API) Routes(m *http.ServeMux) {
	a.manualRoutes(m)
	for path, handler := range map[string]http.HandlerFunc{
		base + "status": a.status, base + "overview": a.overview,
		"/internal/maintenance/recovery/release": a.releaseRecovery,
		base + "window/status":                   a.windowStatus, base + "window": a.setWindow, base + "workloads": a.workloads, base + "configure": a.configure,

		"/internal/model_benchmarks/datasets/search": a.searchDatasets, "/internal/model_benchmarks/datasets/metadata": a.datasetMetadata,
	} {
		m.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if code, msg := identity.InternalAccess(r, a.Secret, "Internal endpoint disabled"); code != 0 {
				identity.PublicError(w, code, msg)
				return
			}
			handler(w, r)
		})
	}
}
func reply(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}
func fail(w http.ResponseWriter, code int, msg string) {
	identity.PublicError(w, code, msg)
}
func receive(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 5_000_000))
	d.DisallowUnknownFields()
	d.UseNumber()
	if err := d.Decode(dst); err != nil || d.Decode(new(any)) != io.EOF {
		fail(w, 422, "Invalid request body")
		return false
	}
	return true
}
func setting(key, fallback string) string {
	if x := strings.TrimSpace(os.Getenv(key)); x != "" {
		return x
	}
	return fallback
}

type window struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	Cutoff   string `json:"benchmark_start_cutoff"`
	Timezone string `json:"timezone"`
}

func clockMinute(v string) bool {
	t, e := time.Parse("15:04", v)
	return e == nil && t.Format("15:04") == v
}

func validate(start, end, zone string) (window, error) {
	s, e := time.Parse("15:04", start)
	if e != nil || s.Format("15:04") != start {
		return window{}, errors.New("Maintenance times must use whole minutes")
	}
	t, e := time.Parse("15:04", end)
	if e != nil || t.Format("15:04") != end {
		return window{}, errors.New("Maintenance times must use whole minutes")
	}
	if t.Sub(s) <= 10*time.Minute {
		return window{}, errors.New("The maintenance window must end on the same day, more than 10 minutes after its start")
	}
	if _, e := time.LoadLocation(zone); e != nil {
		return window{}, e
	}
	return window{start, end, end, zone}, nil
}
func defaults() (window, error) {
	limit, e := strconv.Atoi(setting("LOGOS_MAINTENANCE_MAX_NODES", "1"))
	if e != nil || limit < 1 {
		return window{}, errors.New("LOGOS_MAINTENANCE_MAX_NODES must be a positive integer")
	}
	minute := func(v string) string {
		if t, e := time.Parse("15:04:05", v); e == nil && t.Second() == 0 {
			return t.Format("15:04")
		}
		return v
	}
	return validate(minute(setting("LOGOS_MAINTENANCE_WINDOW_START", "05:00")), minute(setting("LOGOS_MAINTENANCE_WINDOW_END", "08:00")), setting("LOGOS_MAINTENANCE_TIMEZONE", "Europe/Berlin"))
}
func (a *API) readWindow(ctx context.Context) (window, error) {
	d, e := defaults()
	if e != nil {
		return window{}, e
	}
	var start, end sql.NullString
	e = a.DB.QueryRowContext(ctx, `SELECT to_char(window_start,'HH24:MI'),to_char(window_end,'HH24:MI') FROM maintenance_window WHERE singleton`).Scan(&start, &end)
	if e != nil {
		return window{}, e
	}
	if !start.Valid {
		return d, nil
	}
	return validate(start.String, end.String, d.Timezone)
}
func (a *API) windowStatus(w http.ResponseWriter, r *http.Request) {
	v, e := a.readWindow(r.Context())
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	reply(w, 200, map[string]any{"window": v})
}

func (a *API) setWindow(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Start         string `json:"start"`
		End           string `json:"end"`
		ExpectedStart string `json:"expected_start"`
		ExpectedEnd   string `json:"expected_end"`
	}
	if !receive(w, r, &p) {
		return
	}
	if !clockMinute(p.Start) || !clockMinute(p.End) || !clockMinute(p.ExpectedStart) || !clockMinute(p.ExpectedEnd) {
		fail(w, 422, "Maintenance times must use HH:MM")
		return
	}
	d, e := defaults()
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	next, e := validate(p.Start, p.End, d.Timezone)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	old, e := validate(p.ExpectedStart, p.ExpectedEnd, d.Timezone)
	if e != nil {
		fail(w, 400, e.Error())
		return
	}
	tx, e := a.DB.BeginTx(r.Context(), nil)
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	defer tx.Rollback()
	row, e := tx.ExecContext(r.Context(), `UPDATE maintenance_window SET window_start=$1::time,window_end=$2::time WHERE singleton AND coalesce(window_start,$3::time)=$4::time AND coalesce(window_end,$5::time)=$6::time`, next.Start, next.End, d.Start, old.Start, d.End, old.End)
	if e != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	if n, _ := row.RowsAffected(); n == 0 {
		fail(w, 409, "The maintenance window changed. Reopen the editor and try again.")
		return
	}
	if next != old {
		if _, e = tx.ExecContext(r.Context(), `UPDATE nightly_benchmarks SET window_revision=window_revision+1`); e != nil {
			fail(w, 503, "Maintenance window unavailable")
			return
		}
	}
	if tx.Commit() != nil {
		fail(w, 503, "Maintenance window unavailable")
		return
	}
	reply(w, 200, map[string]any{"window": next})
}
