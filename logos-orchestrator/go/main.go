// The native orchestrator accepts GPU provider connections and serves their
// current status to the management API.
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"logos.local/orchestrator/apidocs"
	"logos.local/orchestrator/batchapi"
	"logos.local/orchestrator/catalog"
	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/discovery"
	"logos.local/orchestrator/embeddings"
	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/grpcapi"
	"logos.local/orchestrator/hub"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/inference"
	"logos.local/orchestrator/inferencejobs"
	"logos.local/orchestrator/monitoring"
	"logos.local/orchestrator/nightly"
	"logos.local/orchestrator/profiles"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

// The default Docker bridge policy trusts only the RFC 1918 ranges.
// An explicitly empty environment value disables proxy trust.
//
//go:embed trusted_proxies.cidr
var defaultTrustedProxies string

func configured(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}
func number(key string, fallback, min int) (int, error) {
	n, err := strconv.Atoi(configured(key, strconv.Itoa(fallback)))
	if err != nil || n < min {
		return 0, fmt.Errorf("%s must be an integer >= %d", key, min)
	}
	return n, nil
}

func dataSource() string {
	if v := os.Getenv("LOGOS_DB_URL"); v != "" {
		u, err := url.Parse(v)
		if err == nil && u.Scheme != "" && !u.Query().Has("sslmode") {
			q := u.Query()
			q.Set("sslmode", configured("PGSSLMODE", "prefer"))
			u.RawQuery = q.Encode()
			return u.String()
		}
		return v
	}
	dsn := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(configured("DB_HOST", "logos-db"), configured("DB_PORT", "5432")),
		User: url.UserPassword(configured("DB_USER", "postgres"), os.Getenv("DB_PASSWORD")), Path: "/" + configured("DB_NAME", "logosdb"),
		RawQuery: url.Values{"sslmode": {configured("PGSSLMODE", "prefer")}}.Encode()}
	return dsn.String()
}

func run(ctx context.Context) error {
	pool, err := number("LOGOS_DB_POOL_SIZE", 10, 1)
	if err != nil {
		return err
	}
	overflow, err := number("LOGOS_DB_MAX_OVERFLOW", 20, 0)
	if err != nil {
		return err
	}
	recycle, err := number("LOGOS_DB_POOL_RECYCLE", 1800, 0)
	if err != nil {
		return err
	}
	stale, err := number("LOGOSNODE_STATS_STALE_AFTER_SECONDS", 30, 1)
	if err != nil {
		return err
	}
	networks, err := worker.TrustedNetworks(configured("LOGOS_RATE_LIMIT_TRUSTED_PROXY_CIDRS", defaultTrustedProxies))
	if err != nil {
		return err
	}
	db, err := sql.Open("postgres", dataSource())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxIdleConns(pool)
	db.SetMaxOpenConns(pool + overflow)
	db.SetConnMaxLifetime(time.Duration(recycle) * time.Second)
	owner, err := inference.ClaimRequestOwner(ctx, dataSource())
	if err != nil {
		return err
	}
	defer owner.Close()
	owner.TryRecover(ctx, db)
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	ctx, stopServing := context.WithCancelCause(ctx)
	defer stopServing(nil)
	go owner.Watch(ctx, db, stopServing)
	pg := worker.Postgres{DB: db}
	api := &worker.API{LaneHolds: pg, Registrar: pg, NodeSettings: pg, NodeConfig: pg, Registry: worker.NewRegistry(time.Duration(stale) * time.Second), Identities: pg,
		HFToken: strings.TrimSpace(os.Getenv("HF_TOKEN")), TrustedProxies: networks}
	api.Profiles = profiles.Store{DB: db}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_SHARED_PROFILES"))) {
	case "0", "false", "no", "off":
	default:
		api.ShareProfiles = true
	}
	api.Registry.Profiles = profiles.Store{DB: db}
	api.Registry.Config = pg
	api.Registry.Settings = pg
	api.Registry.ShareProfiles = api.ShareProfiles
	api.Registry.Capabilities = pg
	api.Registry.Platforms = pg
	api.Registry.MLXWorkerKey = pg.MLXWorkerKey
	api.Registry.ColdGuards = pg
	api.Registry.CalibrationDB = db
	if err := api.Registry.LoadLatency(ctx, db); err != nil {
		return fmt.Errorf("load scheduling latency observations: %w", err)
	}
	api.Registry.ProbeLogs = pg
	updates := worker.NewRemoteCodeUpdates(pg, api.Registry)
	for _, conf := range []struct {
		key   string
		limit *int
	}{
		{"LOGOSNODE_STREAM_MAX_CHUNKS", &api.Registry.StreamLimits.Chunks},
		{"LOGOSNODE_STREAM_MAX_CHUNK_BYTES", &api.Registry.StreamLimits.ChunkBytes},
		{"LOGOSNODE_STREAM_MAX_BYTES", &api.Registry.StreamLimits.StreamBytes},
		{"LOGOSNODE_SESSION_MAX_STREAM_BYTES", &api.Registry.StreamLimits.SessionBytes},
	} {
		value, err := number(conf.key, *conf.limit, 1)
		if err != nil {
			return err
		}
		*conf.limit = value
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP"))) {
	case "1", "true", "yes", "on":
		api.AllowInsecure = true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /livez", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	if err := apidocs.Routes(mux, os.Getenv("LOGOS_DOCS_ENABLED"), os.Getenv("LOGOS_DOMAIN")); err != nil {
		return err
	}
	api.Routes(mux)
	rpm, err := number("LOGOS_PUBLIC_ENDPOINT_RPM", 60, 0)
	if err != nil {
		return err
	}
	health := worker.Health{Registry: api.Registry, Inventory: worker.Postgres{DB: db}, TrustedProxies: networks, Secret: os.Getenv("LOGOS_INTERNAL_SECRET"), RPM: rpm}
	health.Cloud = gatewayclient.ReadHealth(os.Getenv("LOGOS_INFERENCE_GATEWAY_URL"), health.Secret)
	health.Routes(mux)
	hub.FromEnvironment(health.Secret).Routes(mux)
	scheduler := worker.SchedulerState{Registry: api.Registry, Store: pg, Secret: health.Secret}
	scheduler.Routes(mux)
	benchmarks := &nightly.API{DB: db, Registry: api.Registry, Secret: health.Secret}
	benchmarks.Routes(mux)
	operations := worker.Operations{Registry: api.Registry, Store: pg, Secret: health.Secret, BenchmarkInsights: benchmarks.BenchmarkInsights}
	operations.Routes(mux)
	go api.Registry.RunAutoShare(ctx, operations.AutoShare)
	diagnostics := worker.Diagnostics{Registry: api.Registry, Store: pg, Secret: health.Secret}
	diagnostics.Routes(mux)
	contexts := worker.ContextWindows{Registry: api.Registry, Store: pg, Secret: health.Secret}
	contexts.Routes(mux)
	failureRPM, err := number("LOGOS_AUTH_FAILURE_RPM", 20, 0)
	if err != nil {
		return err
	}
	keys, err := identity.PreparePostgres(ctx, db)
	if err != nil {
		return fmt.Errorf("prepare caller lookup: %w", err)
	}
	defer keys.Close()
	auth := &identity.Public{Store: keys, Secret: health.Secret, AllowFailure: worker.FailureBudget(failureRPM, networks)}
	publicModels := catalog.Catalog{Store: catalog.Postgres{DB: db}, Auth: auth, Stats: contexts.Stats, Start: time.Now().UTC().Truncate(time.Second)}
	publicModels.Warmup = func(ctx context.Context, key int, model string) (bool, error) {
		providers, err := pg.WarmupProviders(ctx, key, model)
		if err != nil {
			return false, err
		}
		return api.Registry.Announce(model, providers), nil
	}
	publicModels.Routes(mux)
	upstream, err := gatewayclient.New(os.Getenv("LOGOS_INFERENCE_GATEWAY_URL"))
	if err != nil {
		return err
	}
	batches := batchapi.API{Gateway: upstream, Auth: auth, Keys: keys}
	batches.Routes(mux)
	// A deployment-wide timeout overrides the per-stage worker settings.
	workerTimeout := func(key string, fallback time.Duration) time.Duration {
		value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
		if err != nil || value < 1 {
			return fallback
		}
		parsed := inference.Seconds(strconv.Itoa(value))
		if parsed == 0 {
			return fallback
		}
		return parsed
	}
	callTimeout := workerTimeout("LOGOSNODE_INFER_TIMEOUT_SECONDS", 120*time.Second)
	idle := workerTimeout("LOGOSNODE_STREAM_TIMEOUT_SECONDS", callTimeout)
	queueTimeout := 20 * time.Minute
	if global := inference.Seconds(os.Getenv("LOGOS_TIMEOUT_S")); global > 0 {
		queueTimeout = global
		callTimeout = max(time.Second, global.Truncate(time.Second))
		idle = callTimeout
	}
	api.Registry.StreamTimeout = idle
	live := &monitoring.Live{Secret: health.Secret}
	live.Routes(mux)
	trace := &monitoring.Traces{Secret: health.Secret}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_PERF_TRACE"))) {
	case "true", "1", "yes", "on":
		trace.Enabled = true
	}
	trace.Routes(mux)
	metrics := monitoring.NewMetrics(os.Getenv("PROMETHEUS_API_KEY"), api.Registry, health.Cloud)
	metrics.Routes(mux)
	// Reuse the query plan across requests, but read current grants at both
	// initial selection and dispatch after waiting for a worker.
	candidates, err := db.PrepareContext(ctx, string(identity.InferenceCandidates))
	if err != nil {
		return fmt.Errorf("prepare deployment selection: %w", err)
	}
	defer candidates.Close()
	ledger, err := inference.PrepareLedger(ctx, db)
	if err != nil {
		return fmt.Errorf("prepare inference ledger: %w", err)
	}
	defer ledger.Close()
	infer := inference.API{Candidates: candidates, Ledger: ledger, RequestOwner: owner.ID, Metrics: metrics, Live: live, Traces: trace, DB: db, Auth: auth, Workers: api.Registry, ClientIP: health.ClientIP, Timeout: callTimeout, StreamIdle: idle, QueueTimeout: queueTimeout}
	encoder, err := openEncoder()
	if err != nil {
		return fmt.Errorf("open FP32 model classifier: %w", err)
	}
	defer encoder.Close()
	classifier := &classification.LiveCatalog{DB: db, Encoder: encoder}
	infer.FirstTokens = inference.NewFirstTokenWriter(db)
	infer.Classifier = classifier
	infer.EncodeAnswer = encoder.Encode
	discover := discovery.New(db, health.Secret, classifier.Reset)
	discover.Routes(mux)
	infer.Gateway = upstream
	benchmarks.Inference = &infer
	infer.Routes(mux)
	jobs := inferencejobs.New(db, auth, keys, infer.JobTarget, infer.ServeJob, upstream, health.ClientIP)
	if err := jobs.SetPublicOrigin(os.Getenv("LOGOS_GATEWAY_PUBLIC_ORIGIN")); err != nil {
		return err
	}
	jobs.Routes(mux)
	ttl, err := number("LOGOS_BATCH_CREDENTIAL_TTL_S", 300, 1)
	if err != nil {
		return err
	}
	issuer := identity.Issuer{Store: keys, Secret: os.Getenv("LOGOS_INTERNAL_SECRET"), BatchTTL: time.Duration(ttl) * time.Second}
	issuer.Routes(mux)
	handler := publicAPIAliases(protocols.CanonicalPublicPaths(live.Tagged(mux)))
	server := &http.Server{Addr: configured("LOGOS_ORCHESTRATOR_LISTEN", ":8080"), Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	jobCtx, stopJobs := context.WithCancel(ctx)
	var background sync.WaitGroup
	background.Go(func() { jobs.Run(jobCtx) })
	background.Go(func() { infer.FirstTokens.Run(jobCtx) })
	background.Go(func() { metrics.LogCluster(jobCtx, log.Default()) })
	background.Go(func() { discover.Run(jobCtx) })
	background.Go(func() { updates.RunPinChecks(jobCtx) })
	background.Go(func() { updates.Run(jobCtx) })
	background.Go(func() { benchmarks.Run(jobCtx) })
	defer func() {
		stopJobs()
		end, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		if err := benchmarks.Shutdown(end); err != nil {
			log.Printf("benchmark shutdown: %v", err)
		}
		background.Wait()
	}()
	listener, err := net.Listen("tcp", configured("LOGOS_ORCHESTRATOR_GRPC_LISTEN", ":50051"))
	if err != nil {
		return err
	}
	rpc := grpcapi.New(server.Handler)
	result := make(chan error, 2)
	go func() { result <- rpc.Serve(listener) }()
	defer rpc.Stop()
	defer server.Close()
	go func() { result <- server.ListenAndServe() }()
	select {
	case <-ctx.Done():
		end, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		shutdownErr := server.Shutdown(end)
		if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
			return cause
		}
		return shutdownErr
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
func liveness() error {
	host, port, err := net.SplitHostPort(configured("LOGOS_ORCHESTRATOR_LISTEN", ":8080"))
	if err != nil {
		return err
	}
	// Health probes never leave the container or follow a redirect.
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return errors.New("health check requires a local listener address")
	}
	if ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip.To4() == nil {
			host = "::1"
		}
	} else if !ip.IsLoopback() {
		addresses, err := net.InterfaceAddrs()
		if err != nil {
			return err
		}
		local := false
		for _, address := range addresses {
			if n, ok := address.(*net.IPNet); ok && n.IP.Equal(ip) {
				local = true
				break
			}
		}
		if !local {
			return errors.New("health check requires a local listener address")
		}
	}
	endpoint := url.URL{Scheme: "http", Host: net.JoinHostPort(host, port), Path: "/livez"}
	client := http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get(endpoint.String())
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("liveness HTTP %d", res.StatusCode)
	}
	return nil
}

func openEncoder() (*embeddings.Encoder, error) {
	dir := configured("LOGOS_ENCODER_DIR", "/opt/encoder")
	threads, err := number("LOGOS_ENCODER_THREADS", 2, 1)
	if err != nil {
		return nil, err
	}
	return embeddings.Open(dir, filepath.Join(dir, "encoder.onnx"), filepath.Join(dir, "libonnxruntime.so"), threads)
}

func main() {
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer done()
	if len(os.Args) > 1 {
		switch {
		case os.Args[1] == "seed-answers":
			if err := seedAnswers(ctx, os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return
				}
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
		case len(os.Args) == 2 && os.Args[1] == "--healthcheck":
			if err := liveness(); err != nil {
				log.Fatal(err)
			}
		default:
			log.Fatal("usage: logos-orchestrator [--healthcheck | seed-answers --help]")
		}
		return
	}
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
