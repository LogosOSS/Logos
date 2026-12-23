package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func expectProxyRejection(t *testing.T, p *egressProxy, method, target string, code int, reason string) {
	t.Helper()
	client, reader, status := connectFixture(t, p, connectRequest(method, target, "secret"))
	defer client.Close()
	body, err := io.ReadAll(reader)
	if err != nil || !strings.HasPrefix(status, fmt.Sprintf("HTTP/1.1 %d ", code)) || !strings.Contains(string(body), reason) {
		t.Fatalf("%s %s: got %q %q (%v), want %d with %q", method, target, status, body, err, code, reason)
	}
}

func TestInactiveSessionGetsProxyChallenge(t *testing.T) {
	var inactive atomic.Pointer[egressGrant]
	p := setupEgress(t, &inactive)
	expectProxyRejection(t, p, "CONNECT", "packages.example:443", 407, "inactive session")
}

func TestPrivateAddressesNeverReachDialer(t *testing.T) {
	var grant atomic.Pointer[egressGrant]
	grant.Store(&egressGrant{Hosts: []string{"localhost"}})
	p := setupEgress(t, &grant)
	p.lookup = func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || host != "localhost" {
			t.Errorf("unexpected lookup %s %s", network, host)
		}
		return []netip.Addr{netip.MustParseAddr("127.0.0.1"), netip.IPv6Loopback()}, nil
	}
	expectProxyRejection(t, p, "CONNECT", "localhost:443", 403, "public address")
}

func TestUnrestrictedSessionKeepsTransportRules(t *testing.T) {
	var grant atomic.Pointer[egressGrant]
	grant.Store(&egressGrant{Unrestricted: true})
	p := setupEgress(t, &grant)
	expectProxyRejection(t, p, "CONNECT", "other.example:22", 403, "only port 443")
	expectProxyRejection(t, p, "GET", "http://other.example/", 405, "only HTTPS")
	for _, ips := range [][]netip.Addr{nil, {netip.MustParseAddr("127.0.0.1")}} {
		p.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return ips, nil }
		expectProxyRejection(t, p, "CONNECT", "other.example:443", 403, "public address")
	}
}

func TestOnlyBooleanTrueLiftsHostRestrictions(t *testing.T) {
	for _, tc := range []struct {
		name, policy  string
		listed, other bool
	}{
		{"string", `{"hosts":[],"unrestricted":"true"}`, false, false},
		{"restricted", `{"hosts":["packages.example"],"unrestricted":false}`, true, false},
		{"unrestricted", `{"hosts":[],"unrestricted":true}`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := setupGrantBroker(t, func(string) any { return json.RawMessage(tc.policy) })
			grant := proxy.grant(t.Context(), 13, "secret")
			if grant.allows("packages.example") != tc.listed || grant.allows("other.example") != tc.other {
				t.Errorf("unexpected host permissions for %s", tc.policy)
			}
		})
	}
}

func TestGrantCacheRechecksRotatedTokenAndSession(t *testing.T) {
	var current atomic.Value
	current.Store(grantQuery(13, "first"))
	p := setupGrantBroker(t, func(line string) any {
		if line != current.Load().(string) {
			return nil
		}
		return &egressGrant{Hosts: []string{}, Unrestricted: true}
	})
	check := func(id int64, token string, want bool) {
		t.Helper()
		got := p.grant(t.Context(), id, token)
		if (got != nil) != want || got != nil && (!got.Unrestricted || len(got.Hosts) != 0) {
			t.Fatalf("session %d: unexpected grant %+v", id, got)
		}
	}
	check(13, "first", true)
	check(13, "wrong", false)
	check(14, "first", false)
	p.ttl = 0
	current.Store(grantQuery(13, "second"))
	check(13, "first", false)
	check(13, "second", true)
	current.Store("")
	check(13, "second", false)
}

// Observe the next broker request after CONNECT, then wait for the proxy to
// publish its response. A slow test runner can miss any number of earlier ticks.
func awaitPolicyRefresh(t *testing.T, p *egressProxy, requested <-chan struct{}) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	select {
	case <-requested:
	case <-deadline:
		t.Fatal("proxy did not request a fresh policy")
	}
	p.mu.Lock()
	entry := p.grants[13]
	p.mu.Unlock()
	if entry == nil {
		t.Fatal("proxy dropped an authorized session")
	}
	select {
	case <-entry.ready:
		if !entry.grant.allows("packages.example") {
			t.Fatal("renewal returned no usable policy")
		}
	case <-deadline:
		t.Fatal("proxy did not finish renewing the policy")
	}
}

func TestSessionPolicyRefreshKeepsOrClosesTunnel(t *testing.T) {
	for _, mode := range []string{"host", "unrestricted", "runner unavailable"} {
		t.Run(mode, func(t *testing.T) {
			var policy atomic.Pointer[egressGrant]
			policy.Store(sampleGrant())
			if mode == "unrestricted" {
				policy.Store(&egressGrant{Unrestricted: true})
			}
			var observe atomic.Bool
			requested := make(chan struct{})
			p := setupGrantBroker(t, func(line string) any {
				if line != grantQuery(13, "secret") {
					return nil
				}
				if observe.CompareAndSwap(true, false) {
					close(requested)
				}
				return policy.Load()
			})
			p.ttl = 20 * time.Millisecond
			p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{specialPublic[0].Addr()}, nil
			}
			peer, upstream := net.Pipe()
			defer peer.Close()
			defer upstream.Close()
			p.dial = func(context.Context, string, string) (net.Conn, error) { return upstream, nil }
			client, reader, status := connectFixture(t, p, connectRequest("CONNECT", "packages.example:443", "secret"))
			if !strings.HasPrefix(status, "HTTP/1.1 200 ") {
				t.Fatal(status)
			}
			deadline := time.Now().Add(5 * time.Second)
			client.SetDeadline(deadline)
			peer.SetDeadline(deadline)

			observe.Store(true)
			awaitPolicyRefresh(t, p, requested)
			if _, err := io.WriteString(peer, "x"); err != nil {
				t.Fatal(err)
			}
			if b, err := reader.ReadByte(); err != nil || b != 'x' {
				t.Fatalf("authorized tunnel lost: %v", err)
			}

			if mode == "runner unavailable" {
				if err := os.Remove(p.socket); err != nil {
					t.Fatal(err)
				}
			} else {
				policy.Store(&egressGrant{})
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("client remained connected: %v", err)
			}
			if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("upstream remained connected: %v", err)
			}
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.open) != 0 {
				t.Errorf("retained tunnel slots: %v", p.open)
			}
		})
	}
}

func pendingConnect(p *egressProxy) string {
	client, server := net.Pipe()
	defer client.Close()
	client.SetDeadline(time.Now().Add(5 * time.Second))
	go p.handle(server)
	if _, err := io.WriteString(client, connectRequest("CONNECT", "packages.example:443", "secret")); err != nil {
		return err.Error()
	}
	raw, err := io.ReadAll(client)
	if err != nil {
		return err.Error()
	}
	status, _, _ := strings.Cut(string(raw), "\r\n")
	return status
}

func TestPendingLookupsConsumeTunnelSlots(t *testing.T) {
	var grants atomic.Pointer[egressGrant]
	grants.Store(sampleGrant())
	p := setupEgress(t, &grants)
	var lookups atomic.Int32
	gate := make(chan struct{})
	p.lookup = func(ctx context.Context, _, _ string) ([]netip.Addr, error) {
		lookups.Add(1)
		select {
		case <-gate:
		case <-ctx.Done():
		}
		return nil, nil
	}

	const extra = 3
	statuses := make(chan string, maxTunnelsPerSession+extra)
	var clients sync.WaitGroup
	defer clients.Wait()
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	for range maxTunnelsPerSession + extra {
		clients.Go(func() { statuses <- pendingConnect(p) })
	}
	// A connection can only finish before release if its slot was refused.
	for range extra {
		if status := <-statuses; !strings.HasPrefix(status, "HTTP/1.1 429 ") {
			t.Fatalf("expected limit, received %q", status)
		}
	}
	release()
	for range maxTunnelsPerSession {
		if status := <-statuses; !strings.HasPrefix(status, "HTTP/1.1 403 ") {
			t.Fatalf("expected no address, received %q", status)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := lookups.Load(); n != maxTunnelsPerSession || len(p.open) != 0 {
		t.Errorf("lookups=%d, reserved sessions=%d", n, len(p.open))
	}
}

func TestExpiredGrantIsDeniedUntilTheBrokerRecovers(t *testing.T) {
	var policy atomic.Pointer[egressGrant]
	policy.Store(sampleGrant())
	p := setupEgress(t, &policy)
	p.ttl = 0 // Force renewal on the next request without waiting for a timer.
	if !p.grant(t.Context(), 13, "secret").allows("packages.example") {
		t.Fatal("missing initial grant")
	}
	p.ttl = grantTTL
	policy.Store(nil) // The runner returns null when Core is unavailable.
	expectProxyRejection(t, p, "CONNECT", "packages.example:443", 407, "inactive session")

	policy.Store(&egressGrant{Hosts: []string{"new.example"}})
	grant := p.grant(t.Context(), 13, "secret")
	if !grant.allows("new.example") || grant.allows("packages.example") {
		t.Fatal("expected only the current policy on recovery")
	}
}

func TestCancelingOneWaiterPreservesSharedBrokerRequest(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	reply := sync.OnceFunc(func() { close(release) })
	defer reply()
	p := setupGrantBroker(t, func(line string) any {
		calls.Add(1)
		<-release
		if line != grantQuery(13, "secret") {
			return nil
		}
		return sampleGrant()
	})

	first := p.sessionGrant(13, "secret")
	other := p.sessionGrant(13, "secret")
	if first != other {
		t.Fatal("duplicate request for the same grant")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if first.wait(ctx) != nil {
		t.Fatal("canceled waiter received a policy")
	}
	reply()
	if !other.wait(t.Context()).allows("packages.example") || calls.Load() != 1 {
		t.Fatal("second waiter lost the shared policy")
	}
}
