package main

import (
	"slices"
	"testing"
)

func TestLegacyComposeCommands(t *testing.T) {
	const worker = "/usr/local/bin/logos-agent-worker"
	const relay = "/usr/local/bin/logos-model-relay"
	for _, tc := range []struct {
		name     string
		command  []string
		wantPath string
		wantArgs []string
	}{
		{"worker", []string{"-m", "app.worker"}, worker, nil},
		{"worker health", []string{"-m", "app.worker", "--healthcheck"}, worker, []string{"--healthcheck"}},
		{"local", []string{"-m", "app.worker_model", "local"}, relay, []string{"local"}},
		{"cloud", []string{"-m", "app.worker_model", "cloud"}, relay, []string{"cloud"}},
		{"egress", []string{"-m", "app.egress_proxy", "--worker"}, relay, []string{"egress"}},
		{"egress health", []string{"-c", "import socket; socket.create_connection(('127.0.0.1', 3128), 3).close()"}, relay, []string{"egress-healthcheck"}},
		{"model health", []string{"-c", "import urllib.request; urllib.request.urlopen('http://sandbox-model-listener/healthz', timeout=3).close()"}, relay, []string{"healthcheck"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, args := target(tc.command)
			if path != tc.wantPath || !slices.Equal(args, tc.wantArgs) {
				t.Fatalf("target() = %q, %q, want %q, %q", path, args, tc.wantPath, tc.wantArgs)
			}
			cmd := append(slices.Clone(tc.command), "--extra")
			if path, args := target(cmd); path != "" || args != nil {
				t.Fatalf("unexpected match for extra argument: %q, %q", path, args)
			}
		})
	}
}
func TestUnknownWorkerCommandIsRejected(t *testing.T) {
	for _, cmd := range [][]string{nil, {"-m"}, {"-m", "app.worker_model"}, {"-m", "app.worker_model", "unknown"}, {"-c", "print(42)"}} {
		if path, args := target(cmd); path != "" || args != nil {
			t.Errorf("unexpected match for %q: %q, %q", cmd, path, args)
		}
	}
}
