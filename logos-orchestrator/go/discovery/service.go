package discovery

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"logos.local/orchestrator/identity"
)

// Each provider family has a separate interval and at most one queued refresh.
type schedule struct {
	interval time.Duration
	enabled  bool
	wake     chan struct{}
	mu       sync.Mutex
	running  bool
	pending  bool
}

func (s *schedule) trigger() {
	if !s.enabled {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending = true
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *schedule) busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running || s.pending
}

func (s *schedule) run(ctx context.Context, pass func(context.Context)) {
	if !s.enabled {
		return
	}
	s.trigger()
	timer := time.NewTimer(s.interval)
	defer timer.Stop()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.running, s.pending = false, false
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-s.wake:
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		select {
		case <-s.wake:
		default:
		}
		s.pending, s.running = false, true
		s.mu.Unlock()
		pass(ctx)
		s.mu.Lock()
		s.running = false
		s.mu.Unlock()
		timer.Reset(s.interval)
	}
}

type Service struct {
	db              *sql.DB
	client          *http.Client
	web, secret     string
	cloud, azure    *schedule
	probe           bool
	probeTTL        time.Duration
	clearEmbeddings func()
}

func duration(key string, fallback, minSec float64) time.Duration {
	n, e := strconv.ParseFloat(os.Getenv(key), 64)
	if e != nil || math.IsNaN(n) || math.IsInf(n, 0) || n >= float64(math.MaxInt64)/float64(time.Second) {
		n = fallback
	}
	return time.Duration(max(n, minSec) * float64(time.Second))
}

func New(db *sql.DB, secret string, clear func()) *Service {
	scheduled := func(prefix string, seconds float64) *schedule {
		return &schedule{enabled: strings.EqualFold(env(prefix+"_ENABLED", "true"), "true"), interval: duration(prefix+"_INTERVAL_S", seconds, 1), wake: make(chan struct{}, 1)}
	}
	days, err := strconv.Atoi(env("LOGOS_AZURE_BATCH_PROBE_TTL_DAYS", "7"))
	if err != nil || days < 0 || days > 36500 {
		days = 7
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &Service{
		db:              db,
		web:             os.Getenv("LOGOS_WEBSERVICE_URL"),
		secret:          secret,
		clearEmbeddings: clear,
		probe:           strings.EqualFold(env("LOGOS_AZURE_BATCH_PROBE_ENABLED", "true"), "true"),
		probeTTL:        time.Duration(days) * 24 * time.Hour,
		client: &http.Client{
			Transport:     transport,
			Timeout:       duration("LOGOS_CLOUD_MODEL_SYNC_TIMEOUT_S", 30, .1),
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		cloud: scheduled("LOGOS_CLOUD_MODEL_SYNC", 900),
		azure: scheduled("LOGOS_AZURE_SYNC", 86400),
	}
}

func (s *Service) Routes(m *http.ServeMux) {
	m.HandleFunc("GET /internal/cloud_model_sync_status", func(w http.ResponseWriter, r *http.Request) {
		if !identity.AuthorizeInternal(w, r, s.secret, "Internal cloud model sync status endpoint disabled") {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]bool{"running": s.cloud.busy()})
	})
	m.HandleFunc("POST /internal/refresh_pipeline", func(w http.ResponseWriter, r *http.Request) {
		if !identity.AuthorizeInternal(w, r, s.secret, "Internal refresh endpoint disabled") {
			return
		}
		var body *struct {
			Sync    bool `json:"sync_cloud_models"`
			Rebuild bool `json:"rebuild_classifier"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		if dec.Decode(&body) != nil || body == nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "Invalid refresh request", 422)
			return
		}
		// Routing and model weights are read from the database for every selection.
		if body.Rebuild {
			s.clearEmbeddings()
		}
		if body.Sync {
			s.cloud.trigger()
			s.azure.trigger()
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok"}`)
	})
}
func (s *Service) Run(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() { s.cloud.run(ctx, func(ctx context.Context) { s.pass(ctx, false) }) })
	wg.Go(func() { s.azure.run(ctx, func(ctx context.Context) { s.pass(ctx, true) }) })
	wg.Wait()
}
func (s *Service) pass(ctx context.Context, azure bool) {
	ps, e := providers(ctx, s.db, azure)
	if e != nil {
		if ctx.Err() == nil {
			log.Print("cannot read catalog discovery providers")
		}
		return
	}
	for _, p := range ps {
		if ctx.Err() != nil {
			return
		}
		if e := s.syncProvider(ctx, p); e != nil {
			log.Printf("catalog discovery failed for provider ID %d", p.ID)
		}
	}
	if e := s.notify(ctx); e != nil && ctx.Err() == nil {
		log.Print("discovery notifications remain queued")
	}
}
func (s *Service) syncProvider(ctx context.Context, p provider) error {
	// A single database session owns this provider's fetch and commit. A slower
	// replica cannot overwrite a newer catalog after a concurrent pass finishes.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var acquired bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock(194897112,$1::integer)", p.ID).Scan(&acquired); err != nil || !acquired {
		return err
	}
	var next catalog
	var observations map[string]probeState
	if p.Kind == "azure" {
		deps, err := azureList(ctx, s.client, p)
		if err != nil {
			return err
		}
		batch, err := knownBatch(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if s.probe {
			if err := checkProvider(ctx, tx, p, false); err != nil {
				return err
			}
			observations, err = s.probeCatalog(ctx, tx, p, deps, batch)
			if err != nil {
				return err
			}
		}
		next = azurePlan(p, deps, batch)
	} else {
		next, err = cloudModels(ctx, s.client, p)
		if err != nil {
			return err
		}
	}
	if err := persist(ctx, tx, p, next); err != nil {
		return err
	}
	if len(observations) > 0 {
		if err := saveProbes(ctx, tx, p, observations); err != nil {
			return err
		}
	}
	return tx.Commit()
}
