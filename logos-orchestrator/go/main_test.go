package main

import (
	"context"
	"database/sql"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"logos.local/orchestrator/grpcapi/wire"
)

func TestReleaseServerWithMigratedDatabaseAndEncoder(t *testing.T) {
	dsn := os.Getenv("LOGOS_ORCHESTRATOR_CONTRACT_DSN")
	if dsn == "" {
		t.Skip("requires a migrated and seeded process test database")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	if err := db.QueryRow("SELECT current_database()").Scan(&name); err != nil || name != "logos_orchestrator_contract_test" {
		t.Fatal("requires isolated process test database", err)
	}

	const secret = "process-fixture"
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/cloud_health" || r.Header.Get("Authorization") != "Bearer "+secret {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `{"providers":[{"name":"fixture-cloud","state":"up"}]}`)
	}))
	defer gateway.Close()
	address := func() string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	httpAddr, rpcAddr := address(), address()
	for k, v := range map[string]string{
		"LOGOS_DB_URL": dsn, "LOGOS_ORCHESTRATOR_LISTEN": httpAddr, "LOGOS_ORCHESTRATOR_GRPC_LISTEN": rpcAddr,
		"LOGOS_INTERNAL_SECRET": secret, "PROMETHEUS_API_KEY": secret, "LOGOS_INFERENCE_GATEWAY_URL": gateway.URL,
		"LOGOS_CLOUD_MODEL_SYNC_ENABLED": "false", "LOGOS_AZURE_SYNC_ENABLED": "false", "LOGOS_CALIB_ENABLED": "false",
	} {
		t.Setenv(k, v)
	}
	ctx, stop := context.WithCancel(t.Context())
	exited := make(chan struct{})
	var serverErr error
	go func() { defer close(exited); serverErr = run(ctx) }()
	defer func() {
		stop()
		select {
		case <-exited:
			if serverErr != nil {
				t.Error(serverErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("release process failed to stop")
		}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for liveness() != nil {
		if time.Now().After(deadline) {
			t.Fatal("HTTP listener did not become ready")
		}
		select {
		case <-exited:
			t.Fatal("process exited before readiness", serverErr)
		case <-time.After(25 * time.Millisecond):
		}
	}
	for _, tc := range []struct {
		method, path, key, body string
		code                    int
		contains                string
	}{
		{"GET", "/v1/models", "", "", 401, ""},
		{"GET", "/v1/models", "lg-bench-gw-0000", "", 200, "bench-cloud-model"},
		{"GET", "/openai/models/bench-cloud-model", "lg-bench-gw-0000", "", 200, "bench-cloud-model"},
		{"GET", "/internal/cloud_model_sync_status", secret, "", 200, `"running":false`},
		{"POST", "/internal/refresh_pipeline", secret, `{"rebuild_classifier":true}`, 200, `"status":"ok"`},
		{"POST", "/internal/model_benchmarks/nightly/window/status", secret, "{}", 200, "benchmark_start_cutoff"},
		{"POST", "/internal/model_benchmarks/nightly/overview", secret, "{}", 200, "schedules"},
		{"GET", "/metrics", "invalid", "", 401, ""},
		{"GET", "/metrics", secret, "", 200, `logos_cloud_provider_up{provider="fixture-cloud"} 1`},
	} {
		req, err := http.NewRequestWithContext(ctx, tc.method, "http://"+httpAddr+tc.path, strings.NewReader(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tc.key != "" {
			req.Header.Set("Authorization", "Bearer "+tc.key)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || res.StatusCode != tc.code || !strings.Contains(string(data), tc.contains) {
			t.Errorf("%s %s returned %d %q (%v)", tc.method, tc.path, res.StatusCode, data, err)
		}
	}
	rpc, err := grpc.NewClient("passthrough:///"+rpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer rpc.Close()
	rpcCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	stream, err := wire.NewLogosClient(rpc).Generate(rpcCtx, &wire.GenerateRequest{Path: "chat/completions", Payload: "{}"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = stream.Recv(); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected unauthenticated gRPC response, got %v", err)
	}
}

func TestLivenessOnlyProbesLocalListener(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/livez" {
			t.Errorf("redirect followed to %s", r.URL.Path)
		}
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer server.Close()
	_, port, _ := net.SplitHostPort(server.Listener.Addr().String())
	for _, host := range []string{"", "localhost", "0.0.0.0", "127.0.0.1"} {
		t.Setenv("LOGOS_ORCHESTRATOR_LISTEN", net.JoinHostPort(host, port))
		if err := liveness(); err == nil || !strings.Contains(err.Error(), "302") {
			t.Fatalf("%s: %v", host, err)
		}
	}
	for _, host := range []string{"remote.invalid", "192.0.2.1"} {
		t.Setenv("LOGOS_ORCHESTRATOR_LISTEN", net.JoinHostPort(host, port))
		if err := liveness(); err == nil || !strings.Contains(err.Error(), "local listener") {
			t.Fatalf("%s: %v", host, err)
		}
	}
}
