package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinkCredentialSelection(t *testing.T) {
	resetManagerLayout(t)
	const base = "https://control.invalid/"
	const node = "node-fixture"
	const deployer = "deployer-fixture"
	for _, tc := range []struct {
		kind, url, worker, manager, want string
	}{
		{"worker", base, node, deployer, node},
		{"worker", base, "", deployer, ""},
		{"worker", "", node, "", ""},
		{"worker", base, "", "", ""},
		{"worker", "ftp://control.invalid", node, "", ""},
		{"worker", "invalid", node, "", ""},
		{"core", base, node, deployer, deployer},
		{"core", base, node, "", ""},
		{"agent_worker", base, node, deployer, deployer},
		{"unknown", base, node, deployer, node},
	} {
		t.Setenv("NODE_MANAGER_KIND", tc.kind)
		t.Setenv("NODE_MANAGER_LOGOS_URL", tc.url)
		t.Setenv("NODE_MANAGER_NODE_KEY", tc.worker)
		t.Setenv("NODE_MANAGER_DEPLOYER_KEY", tc.manager)
		e := configuredEngine(false)
		if tc.kind == "unknown" && e.kind != "worker" {
			t.Fatal("unexpected fallback")
		}
		printed := fmt.Sprintf("%+v %#v", e, e)
		if strings.Contains(printed, node) || strings.Contains(printed, deployer) {
			t.Error("credential in engine settings")
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel() // Never start the polling request.
		link := startLogosLink(ctx, e)
		if tc.want == "" {
			if link != nil {
				t.Error("unexpected link", tc.kind, tc.url)
			}
			continue
		}
		if link == nil || link.key != tc.want || link.endpoint != base+"api/deployments/deployer" {
			t.Error("incorrect link", tc.kind)
		}
	}
}

func TestLinkCoreHealthAddress(t *testing.T) {
	resetManagerLayout(t)
	fakeDocker(t, "exit 0")
	t.Setenv("NODE_MANAGER_KIND", "core")
	t.Setenv("NODE_MANAGER_DEPLOYER_KEY", "fixture")
	t.Setenv("NODE_MANAGER_LOGOS_URL", "https://control.invalid/")
	before := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = before })
	var requested string
	http.DefaultTransport = maintenanceTransport(func(req *http.Request) (*http.Response, error) {
		requested = req.URL.String()
		return reportReply(200, "{}")
	})
	for _, tc := range []struct{ override, expected string }{
		{"", "https://control.invalid/api/info"},
		{"https://health.invalid/up", "https://health.invalid/up"},
	} {
		t.Setenv("NODE_MANAGER_CORE_HEALTH_URL", tc.override)
		ok, _, err := configuredEngine(false).checkProject(t.Context(), change{})
		if !ok || err != nil || requested != tc.expected {
			t.Fatal("wrong core health probe", requested, err)
		}
	}
}

func TestLinkComposeEnvironmentValues(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	const key = "LOGOS_WEBSERVICE_REPLICAS"
	if envFileValue(path, key) != "" {
		t.Fatal("missing file has a value")
	}
	for _, tc := range []struct{ input, value string }{
		{key + `="2"`, "2"},
		{key + "=3\n" + key + "=4", "4"},
		{key + "='5'", "5"},
		{"  " + key + " = 6 ", "6"},
		{"OTHER=1", ""},
		{key + `="a\"b"`, `a"b`},
	} {
		if err := os.WriteFile(path, []byte(tc.input+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := envFileValue(path, key); got != tc.value {
			t.Errorf("%q gave %q", tc.input, got)
		}
	}
}
