package main

import (
	"strings"
	"sync/atomic"
	"testing"
)

func TestPlainHTTPDoesNotRequestSessionCredentials(t *testing.T) {
	p := setupGrantBroker(t, func(string) any {
		t.Error("plain HTTP requested a grant")
		return nil
	})
	client, _, status := connectFixture(t, p, "GET http://packages.example/ HTTP/1.1\r\nHost: packages.example\r\n\r\n")
	defer client.Close()
	if !strings.HasPrefix(status, "HTTP/1.1 405 ") {
		t.Fatalf("unexpected status %q", status)
	}
}

func TestRestrictedTargetsAreRejectedBeforeLookup(t *testing.T) {
	var policy atomic.Pointer[egressGrant]
	policy.Store(sampleGrant())
	proxy := setupEgress(t, &policy)
	expectProxyRejection(t, proxy, "CONNECT", "packages.example:22", 403, "only port 443")
	expectProxyRejection(t, proxy, "CONNECT", "other.example:443", 403, "not an allowed host")
}

func TestEgressStartupReportsMissingBrokerBeforeListening(t *testing.T) {
	t.Setenv("LOGOS_AGENT_EGRESS_GRANT_SOCKET", "")
	t.Setenv("LOGOS_AGENT_EGRESS_LISTEN_PORT", "65536")
	if err := serveEgress(); err == nil || !strings.Contains(err.Error(), "requires the worker grant socket") {
		t.Fatalf("expected missing grant socket error, got %v", err)
	}
}
