package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

const fixtureScratchSource = "/var/lib/docker/volumes/fixture-verifier/_data"

func mountedVerifier(t *testing.T, next http.RoundTripper) http.RoundTripper {
	t.Helper()
	if os.Getenv("LOGOS_TEST_MOUNTED_VERIFIER") != "1" {
		t.Skip("requires a fresh mounted Docker volume")
	}
	const name = "fixture-verifier"
	const source = fixtureScratchSource
	t.Setenv("LOGOS_AGENT_VERIFICATION_SCRATCH_VOLUME", name)
	t.Setenv("LOGOS_AGENT_VERIFICATION_SCRATCH_MAX_GIB", "1")
	t.Setenv("LOGOS_AGENT_VERIFICATION_SCRATCH_MIN_FREE_GIB", "1")
	t.Setenv("LOGOS_AGENT_SESSION_UID", "10001")
	hostname, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	return roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/volumes/" + name:
			return response(200, record{"Name": name, "Driver": "local", "Mountpoint": source}), nil
		case "/v1.45/containers/" + hostname + "/json":
			return response(200, record{"Id": hostname, "Mounts": []record{{"Type": "volume", "Name": name, "Source": source, "Destination": scratchRoot, "RW": true}}}), nil
		}
		return next.RoundTrip(req)
	})
}

func TestDockerMountedScratch(t *testing.T) {
	var active string
	e := &engine{owner: "owner", http: &http.Client{Transport: mountedVerifier(t, roundTrip(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1.45/containers/json":
			if active != "" {
				return response(200, []record{{"Id": "verifier", "Labels": record{ownerLabel: "owner", "logos.agent.managed": "true", scratchLabel: "true"}, "Mounts": []record{{"Source": filepath.Join(fixtureScratchSource, active)}}}}), nil
			}
			return response(200, []any{}), nil
		default:
			return nil, fmt.Errorf("unexpected engine request: %s", req.URL)
		}
	}))}}
	var slot string
	run := func(_ context.Context, s *scratchSpace) error {
		slot = s.slot
		b, err := os.ReadFile(filepath.Join(scratchRoot, slot, markerFile))
		if err != nil {
			return err
		}
		if string(b) != s.marker || len(b) != 64 || !slotName.MatchString(slot) {
			return fmt.Errorf("invalid scratch slot proof")
		}
		return os.WriteFile(filepath.Join(scratchRoot, slot, "fixture.txt"), []byte("private build input"), 0600)
	}
	if err := e.withScratch(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(scratchRoot, slot)); !os.IsNotExist(err) {
		t.Fatal("released slot remains", err)
	}
	if err := e.withScratch(t.Context(), func(ctx context.Context, s *scratchSpace) error {
		active = s.slot
		return run(ctx, s)
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(scratchRoot, slot)); err != nil {
		t.Fatal("mounted slot was deleted", err)
	}
	if err := e.withScratch(t.Context(), run); err == nil {
		t.Fatal("admitted a new verifier over an active slot")
	}
	active = ""
	if err := e.withScratch(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(scratchRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if slotName.MatchString(entry.Name()) {
			t.Fatal("released scratch was retained", entry.Name())
		}
	}
}

func TestVerifierContainerRejectsSharedStateAndTokens(t *testing.T) {
	s := newSessionManager(&worker{cfg: config{workspace: "fixture"}, core: &coreClient{}, engine: &engine{http: &http.Client{}}})
	j := jobFiles{id: 1, mb: 512}
	scratch := &scratchSpace{volume: "fixture-verifier", slot: "verifier-0123456789abcdef0123456789abcdef"}
	for _, vars := range []map[string]string{{"GH_TOKEN": "synthetic"}, {"GIT_SSH_COMMAND": "synthetic"}, {"ANTHROPIC_AUTH_TOKEN": "synthetic"}} {
		if _, err := s.container(t.Context(), j, "verify", "none", vars, scratch); err == nil {
			t.Fatal("accepted verifier credential")
		}
	}
	if _, err := s.container(t.Context(), j, "verify", "host", nil, scratch); err == nil {
		t.Fatal("accepted connected verifier")
	}
	if _, err := s.container(t.Context(), j, "verify", "none", nil, nil); err == nil {
		t.Fatal("accepted unreserved verifier")
	}
}
