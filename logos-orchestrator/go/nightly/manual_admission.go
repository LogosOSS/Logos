package nightly

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/worker"
)

const targetQuery = `SELECT mp.id,m.id,m.name,p.id,coalesce(p.provider_type::text,''),p.name,coalesce(nullif(mp.endpoint,''),p.base_url,''),coalesce(nullif(mp.api_key,''),p.api_key,'') FROM model_provider mp JOIN models m ON m.id=mp.model_id JOIN providers p ON p.id=mp.provider_id WHERE mp.id=$1`

type rowGetter interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func exactTarget(ctx context.Context, db rowGetter, pair int64) (t benchmarkTarget, e error) {
	e = db.QueryRowContext(ctx, targetQuery, pair).Scan(&t.Pair, &t.Model, &t.Name, &t.Provider, &t.Kind, &t.ProviderName, &t.Endpoint, &t.Credential)
	if errors.Is(e, sql.ErrNoRows) {
		return t, maintenanceError{404, "Provider-model pair not found"}
	}
	t.Kind = strings.ToLower(strings.ReplaceAll(t.Kind, "_", ""))
	t.Endpoint = strings.TrimSpace(t.Endpoint)
	t.Credential = strings.TrimSpace(t.Credential)
	return t, e
}

func secureTarget(raw string) (*url.URL, bool) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return u, u.Scheme == "https" || u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback())
}

func (a *API) checkCloudSpend(ctx context.Context, id int64) error {
	switch gatewayclient.ProviderSpend(ctx, benchmarkClient, os.Getenv("LOGOS_INFERENCE_GATEWAY_URL"), a.Secret, id) {
	case 204:
		return nil
	case 402:
		return maintenanceError{402, "Provider monthly spend limit reached"}
	default:
		return maintenanceError{503, "Provider monthly spend limit is unavailable"}
	}
}

func (a *API) checkDatasets(ctx context.Context, configs []runSettings) error {
	cached := map[datasetSelection][]string{}
	r, e := http.NewRequestWithContext(ctx, "GET", "http://localhost", nil)
	if e != nil {
		return e
	}
	for _, s := range configs {
		if s.Workload != nil {
			continue
		}
		sel := datasetSelection{s.Dataset, s.Subset, s.Split}
		columns, ok := cached[sel]
		if !ok {
			meta, problem := a.datasetInfo(r, sel)
			if problem != nil {
				return maintenanceError{problem.status, problem.message}
			}
			columns, _ = meta["text_columns"].([]string)
			cached[sel] = columns
		}
		if !slices.Contains(columns, s.TextColumn) {
			return maintenanceError{400, "Select a valid text column for the dataset."}
		}
	}
	return nil
}

type admittedRun struct {
	id                  int64
	done                <-chan struct{}
	provider            int64
	providerName, model string
}

// Live calibration always has priority. Queued work holds its place only
// within the maintenance window, including while its worker is draining.
func (a *API) benchmarksMustWait(ctx context.Context, inWindow bool) (bool, error) {
	if a.Registry == nil {
		return false, nil
	}
	if len(a.Registry.CalibratingProviders()) > 0 {
		return true, nil
	}
	return a.Registry.PendingCalibration(ctx, inWindow)
}

func (a *API) submitBenchmark(ctx context.Context, req runRequest, kind string, parent *worker.BenchmarkReservation, baseline data) (int64, <-chan struct{}, error) {
	accepted, e := a.admitBenchmark(ctx, req, kind, parent, baseline)
	return accepted.id, accepted.done, e
}
func (a *API) admitBenchmark(ctx context.Context, req runRequest, kind string, parent *worker.BenchmarkReservation, baseline data) (admittedRun, error) {
	configs, _ := req.configs()
	if kind == "" {
		if e := req.manualAllowed(); e != nil {
			return admittedRun{}, maintenanceError{400, e.Error()}
		}
	} else if parent == nil || parent.Lane() == "" || !parent.Current() {
		return admittedRun{}, busy("Nightly benchmark no longer owns its pinned lane")
	}
	if e := a.checkDatasets(ctx, configs); e != nil {
		return admittedRun{}, e
	}
	t, e := exactTarget(ctx, a.DB, req.Pair)
	if e != nil {
		return admittedRun{}, e
	}
	if t.Kind == "cloud" {
		if e := a.checkCloudSpend(ctx, t.Provider); e != nil {
			return admittedRun{}, e
		}
	}
	if kind == "" && a.Registry != nil {
		inWindow, err := a.canStart(ctx, time.Now())
		if err != nil {
			return admittedRun{}, err
		}
		pending, err := a.benchmarksMustWait(ctx, inWindow)
		if err != nil {
			return admittedRun{}, err
		}
		if pending {
			return admittedRun{}, busy("Calibration has priority over benchmarks")
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.stopping {
		return admittedRun{}, busy("Benchmark service is stopping")
	}
	if kind != "" {
		ready, e := a.canStart(ctx, time.Now())
		if e != nil {
			return admittedRun{}, e
		}
		if !ready {
			return admittedRun{}, busy("window_closed")
		}
	}
	tx, e := a.DB.BeginTx(ctx, nil)
	if e != nil {
		return admittedRun{}, e
	}
	defer tx.Rollback()
	cur, e := exactTarget(ctx, tx, req.Pair)
	if e != nil {
		return admittedRun{}, e
	}
	if cur != t {
		return admittedRun{}, busy("Benchmark target changed during admission. Retry the request.")
	}
	if kind == "" {
		limit, e := nodeLimit()
		if e != nil {
			return admittedRun{}, e
		}
		var admitted bool
		e = tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1) AND NOT EXISTS(SELECT FROM nightly_benchmarks WHERE recovery IS NOT NULL) AND NOT EXISTS(SELECT FROM maintenance_calibration) AND NOT EXISTS(SELECT FROM maintenance_benchmark WHERE provider_id=$2 OR provider_id IS NULL) AND NOT EXISTS(SELECT FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'provider_id'=$3) AND (SELECT count(*) FROM (SELECT id FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') UNION SELECT job_id FROM maintenance_benchmark) active)<$4`, clusterLockID, t.Provider, strconv.FormatInt(t.Provider, 10), limit).Scan(&admitted)
		if e != nil {
			return admittedRun{}, e
		}
		if !admitted {
			return admittedRun{}, busy("Maintenance capacity or the selected worker is reserved")
		}
	}
	job := &manualJob{target: t, done: make(chan struct{}), baseline: baseline, recheck: req.recheck}
	var sessionID any
	rt := data{}
	laneID := ""
	if t.Kind == "logosnode" {
		if a.Registry == nil || a.Registry.ColdGuards == nil {
			return admittedRun{}, maintenanceError{503, "Benchmark lane preparation is unavailable"}
		}
		s, e := a.Registry.Snapshot(t.Provider)
		if e != nil {
			return admittedRun{}, maintenanceError{503, fmt.Sprintf("Provider %s is offline", t.ProviderName)}
		}
		if !s.HasStatus {
			return admittedRun{}, maintenanceError{503, "Provider has not sent its first status yet"}
		}
		rt = runtimeData(s)
		sessionID = s.ID
		if parent != nil {
			laneID = parent.Lane()
		}
	} else {
		u, secure := secureTarget(t.Endpoint)
		if u == nil || u.Scheme != "https" && u.Scheme != "http" {
			return admittedRun{}, busy("Provider-model pair has no valid endpoint")
		}
		if t.Credential != "" && !secure {
			return admittedRun{}, busy("Provider credentials require HTTPS (plain HTTP is allowed only on loopback)")
		}
	}
	limits, e := workerLimits(rt, t.Name, laneID, baseline)
	if e != nil {
		return admittedRun{}, busy(e.Error())
	}
	for _, s := range configs {
		if s.Workload != nil {
			if t.Kind != "logosnode" {
				return admittedRun{}, maintenanceError{400, "Request replay requires a Logos worker"}
			}
			work, _, e := a.loadSnapshot(ctx, *s.Workload, t.Model)
			if e != nil {
				return admittedRun{}, e
			}
			if s.Samples != work.Count {
				return admittedRun{}, maintenanceError{400, "Sample size must equal the frozen request count"}
			}
		}
		if len(s.Overrides) > 0 && t.Kind != "logosnode" {
			return admittedRun{}, maintenanceError{400, "Serving overrides require a Logos worker with capacity planning"}
		}
		if e := validateWorkerOverrides(s.Overrides, limits, kind != ""); e != nil {
			return admittedRun{}, maintenanceError{400, e.Error()}
		}
	}
	var active bool
	e = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM jobs WHERE environment='model-provider-benchmark' AND status IN('pending','running') AND request_payload->>'provider_id'=$1)`, strconv.FormatInt(t.Provider, 10)).Scan(&active)
	if e != nil {
		return admittedRun{}, e
	}
	if active {
		return admittedRun{}, busy("A benchmark is already running on " + t.ProviderName)
	}
	raw, e := json.Marshal(req)
	if e != nil {
		return admittedRun{}, e
	}
	var payload data
	if e = decode(raw, &payload); e != nil {
		return admittedRun{}, e
	}
	payload["nightly"], payload["model_id"], payload["model_name"], payload["provider_id"], payload["provider_name"], payload["provider_session_id"] = kind != "", t.Model, t.Name, t.Provider, t.ProviderName, sessionID
	raw, e = json.Marshal(payload)
	if e != nil {
		return admittedRun{}, e
	}
	var id int64
	e = tx.QueryRowContext(ctx, `INSERT INTO jobs(status,request_payload,environment) VALUES('pending',$1::jsonb,'model-provider-benchmark') RETURNING id`, string(raw)).Scan(&id)
	if e != nil {
		return admittedRun{}, e
	}
	if kind != "" {
		e = journalJob(ctx, tx, req.Pair, id, kind)
		if e == nil && req.recheck != nil {
			// Refuse dispatch unless the child and its evidence are durable together.
			e = req.recheck.recordJob(ctx, tx, req.Pair, id)
		}
	} else {
		_, e = tx.ExecContext(ctx, "INSERT INTO maintenance_benchmark(job_id,provider_id) VALUES($1,$2)", id, t.Provider)
	}
	if e != nil {
		return admittedRun{}, e
	}
	if t.Kind == "logosnode" {
		job.hold, e = a.Registry.ReserveBenchmark(t.Provider, sessionID.(string), t.Name, id, parent)
		if e != nil {
			return admittedRun{}, busy(e.Error())
		}
	}
	if e = tx.Commit(); e != nil {
		if job.hold != nil {
			job.hold.Release()
		}
		return admittedRun{}, e
	}
	job.ctx, job.cancel = context.WithCancel(context.WithoutCancel(ctx))
	if a.jobs == nil {
		a.jobs = map[int64]*manualJob{}
	}
	a.jobs[id] = job
	go a.executeBenchmark(id, req, job)
	return admittedRun{id, job.done, t.Provider, t.ProviderName, t.Name}, nil
}
