package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallationRequiresPersistedCoreAndWorker(t *testing.T) {
	const core = "https://core.invalid/api"
	dir := t.TempDir()
	path := filepath.Join(dir, ".worker-identity.json")
	if _, lock, err := acquireIdentity(dir, core, ""); err == nil {
		lock.Close()
		t.Error("an unconfigured worker claimed the identity volume")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unconfigured worker persisted an identity: %v", err)
	}
	for _, field := range []string{"core_url", "worker_id", "installation_id"} {
		for _, missing := range []bool{false, true} {
			saved := record{"core_url": core, "worker_id": "fixture", "installation_id": "12345678-9abc-4def-8123-456789abcdef"}
			if missing {
				delete(saved, field)
			} else {
				saved[field] = nil
			}
			b, err := json.Marshal(saved)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, b, 0600); err != nil {
				t.Fatal(err)
			}
			if _, lock, err := acquireIdentity(dir, core, "fixture"); err == nil {
				lock.Close()
				t.Errorf("accepted incomplete binding %s", b)
			}
		}
	}
}

func TestInstallationUsesCanonicalOwnerLabel(t *testing.T) {
	dir := t.TempDir()
	const owner = "12345678-9abc-4def-8123-456789abcdef"
	const core = "https://core.invalid/api"
	saved, err := json.Marshal(identity{Core: core, Worker: "fixture", Installation: strings.ToUpper(owner)})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, ".worker-identity.json"), saved, 0600); err != nil {
		t.Fatal(err)
	}
	id, lock, err := acquireIdentity(dir, core, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if id.Installation != owner {
		t.Errorf("wrong engine owner label: %s", id.Installation)
	}
}

func TestEngineAndInstallationRemainBoundAcrossRestart(t *testing.T) {
	const core = "https://core.invalid/api"
	dir := t.TempDir()
	path := filepath.Join(dir, ".docker-engine")
	id, lock, err := acquireIdentity(dir, core, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	label := id.Installation
	bind := func(daemon string) error {
		id, lock, err := acquireIdentity(dir, core, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		e := &engine{owner: id.Installation, http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" || req.URL.Path != "/v1.45/volumes/logos_agent_worker_engine_owner" {
				t.Fatalf("unexpected owner volume request %s %s", req.Method, req.URL)
			}
			return response(200, volume{Labels: map[string]string{ownerLabel: label}}), nil
		})}}
		return e.bind(t.Context(), dir, engineInfo{ID: daemon})
	}
	if err := bind(""); err == nil || !strings.Contains(err.Error(), "did not provide its ID") {
		t.Fatalf("engine without an ID: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("binding created without engine ID: %v", err)
	}
	for range 2 {
		if err := bind("engine-a"); err != nil {
			t.Fatal(err)
		}
	}
	if err := bind("engine-b"); err == nil {
		t.Fatal("installation changed engines")
	}
	label = "foreign"
	if err := bind("engine-a"); err == nil {
		t.Fatal("engine changed installations")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "engine-a" {
		t.Fatalf("binding changed: %q, %v", b, err)
	}
}

func TestAgentCreationIntentPersistsAndCannotBeReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "13")
	if err := markAgentCreation(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing state directory: %v", err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := markAgentCreation(dir); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "agent-create-intent")
	first, err := os.Lstat(path)
	if err != nil || !first.Mode().IsRegular() {
		t.Fatalf("missing creation intent: %v", err)
	}
	if err := markAgentCreation(dir); !errors.Is(err, os.ErrExist) {
		t.Fatalf("second create: %v", err)
	}
	again, err := os.Lstat(path)
	if err != nil || !os.SameFile(first, again) {
		t.Fatalf("creation intent was replaced: %v", err)
	}
}
