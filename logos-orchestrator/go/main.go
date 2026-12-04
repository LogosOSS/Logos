// The native orchestrator accepts GPU provider connections and serves their
// current status to the management API.
package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "github.com/lib/pq"
	"logos.local/orchestrator/worker"
)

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
		return v
	}
	dsn := url.URL{Scheme: "postgresql", Host: net.JoinHostPort(configured("DB_HOST", "logos-db"), configured("DB_PORT", "5432")),
		User: url.UserPassword(configured("DB_USER", "postgres"), os.Getenv("DB_PASSWORD")), Path: "/" + configured("DB_NAME", "logosdb"),
		RawQuery: url.Values{"sslmode": {configured("PGSSLMODE", "disable")}}.Encode()}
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
	networks, err := worker.TrustedNetworks(configured("LOGOS_RATE_LIMIT_TRUSTED_PROXY_CIDRS", "10.0.0.0/8,172.16.0.0/12,192.168.0.0/16"))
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
	api := &worker.API{Registry: worker.NewRegistry(time.Duration(stale) * time.Second), Identities: worker.Postgres{DB: db},
		HFToken: strings.TrimSpace(os.Getenv("HF_TOKEN")), TrustedProxies: networks}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LOGOS_NODE_DEV_ALLOW_INSECURE_HTTP"))) {
	case "1", "true", "yes", "on":
		api.AllowInsecure = true
	}
	mux := http.NewServeMux()
	api.Routes(mux)
	server := &http.Server{Addr: configured("LOGOS_ORCHESTRATOR_LISTEN", ":8080"), Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	result := make(chan error, 1)
	go func() { result <- server.ListenAndServe() }()
	select {
	case <-ctx.Done():
		end, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer done()
		return server.Shutdown(end)
	case err := <-result:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}
func main() {
	ctx, done := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer done()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}
