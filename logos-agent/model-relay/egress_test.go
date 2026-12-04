package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sampleGrant() *egressGrant {
	return &egressGrant{Status: "running", TokenHash: fmt.Sprintf("%x", sha256.Sum256([]byte("secret"))), Hosts: []string{"packages.example", "*.assets.example"}}
}

func setupEgress(t *testing.T, grant *atomic.Pointer[egressGrant]) *egressProxy {
	t.Helper()
	startRelay(t, "local", func(w http.ResponseWriter, req *http.Request) {
		var data struct {
			ID int64 `json:"session_id"`
		}
		if req.Method != "POST" || req.URL.Path != "/api/agent/worker/v1/store/egress_grant" ||
			req.Header.Get("Authorization") != "Bearer "+testKey || req.Header.Get("X-Logos-Installation") != testID ||
			json.NewDecoder(req.Body).Decode(&data) != nil || data.ID != 13 {
			t.Error("unexpected Core grant request")
		}
		if grant.Load() == nil {
			w.WriteHeader(503)
			return
		}
		json.NewEncoder(w).Encode(grant.Load())
	})
	p, err := newEgressProxy()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.client.CloseIdleConnections)
	return p
}

func connectRequest(method, target, token string) string {
	auth := base64.StdEncoding.EncodeToString([]byte("session-13:" + token))
	return fmt.Sprintf("%s %s HTTP/1.1\r\nProxy-Authorization: Basic %s\r\n\r\n", method, target, auth)
}

func connectFixture(t *testing.T, p *egressProxy, request string) (net.Conn, *bufio.Reader, string) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close() })
	client.SetDeadline(time.Now().Add(5 * time.Second))
	go p.handle(server)
	if _, err := io.WriteString(client, request); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	return client, reader, status
}

func TestEgressRefusals(t *testing.T) {
	var grant atomic.Pointer[egressGrant]
	grant.Store(sampleGrant())
	p := setupEgress(t, &grant)
	for _, tc := range []struct {
		method, target, token string
		status                int
	}{
		{"GET", "packages.example:443", "secret", 405}, {"CONNECT", "packages.example:80", "secret", 403},
		{"CONNECT", "packages.example:443", "", 407}, {"CONNECT", "packages.example:443", "wrong", 407},
		{"CONNECT", "assets.example:443", "secret", 403}, {"CONNECT", "other.example:443", "secret", 403},
		{"CONNECT", "packages.example:443", "secret", 403},
	} {
		p.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("192.0.2.1")}, nil
		}
		p.dial = func(context.Context, string, string) (net.Conn, error) {
			t.Error("refused target reached dialer")
			return nil, net.ErrClosed
		}
		client, _, status := connectFixture(t, p, connectRequest(tc.method, tc.target, tc.token))
		client.Close()
		if !strings.HasPrefix(status, fmt.Sprintf("HTTP/1.1 %d ", tc.status)) {
			t.Errorf("%s %s: %q, want %d", tc.method, tc.target, status, tc.status)
		}
	}
}

func TestEgressRevocationStopsOpenTunnel(t *testing.T) {
	var grant atomic.Pointer[egressGrant]
	grant.Store(sampleGrant())
	p := setupEgress(t, &grant)
	p.ttl = 400 * time.Millisecond
	const approved = "93.184.216.34"
	p.lookup = func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host != "a.assets.example" {
			t.Errorf("unexpected lookup %q", host)
		}
		return []netip.Addr{netip.MustParseAddr(approved)}, nil
	}
	peer, upstream := net.Pipe()
	defer peer.Close()
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != approved+":443" {
			t.Errorf("dial address %q, want validated IP", addr)
		}
		return upstream, nil
	}
	client, reader, status := connectFixture(t, p, connectRequest("CONNECT", "a.assets.example:443", "secret")+"hello")
	if !strings.HasPrefix(status, "HTTP/1.1 200 ") {
		t.Fatal(status)
	}
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	data := make([]byte, 5)
	if _, err := io.ReadFull(peer, data); err != nil || string(data) != "hello" {
		t.Fatalf("queued tunnel bytes %q, err %v", data, err)
	}
	go io.WriteString(peer, "reply")
	if _, err := io.ReadFull(reader, data); err != nil || string(data) != "reply" {
		t.Fatalf("return tunnel bytes %q, err %v", data, err)
	}
	grant.Store(nil)
	client.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := reader.ReadByte(); err != io.EOF {
		t.Fatalf("tunnel remained open after losing Core: %v", err)
	}
}

func TestEgressGrantAndAddressRules(t *testing.T) {
	for _, ip := range []string{"127.0.0.1", "100.64.0.1", "192.0.0.100", "203.0.113.8", "198.18.1.1", "240.0.0.1",
		"::1", "fc11::1", "::ffff:10.1.2.3", "2001:db8::1", "2002::1", "3fff::1", "64:ff9b:1::1", "fe80::1%lo"} {
		if publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("classified %s as public", ip)
		}
	}
	for _, ip := range []string{"192.0.0.9", "93.184.216.34", "::ffff:93.184.216.34", "2001:3::1", "2606:4700::1111"} {
		if !publicAddress(netip.MustParseAddr(ip)) {
			t.Errorf("refused public address %s", ip)
		}
	}
	g := sampleGrant()
	if !g.allows("A.Assets.Example.") || g.allows("assets.example") || g.allows("packages.example.other") {
		t.Fatal("incorrect exact or wildcard grant")
	}
	g.Unrestricted = true
	if !g.allows("other.example") || !g.authenticates("secret") || g.authenticates("wrong") {
		t.Fatal("unrestricted egress must authenticate")
	}
	g.Status = "succeeded"
	if g.authenticates("secret") {
		t.Fatal("completed session remained active")
	}
}

func TestEgressSlotLimit(t *testing.T) {
	p := &egressProxy{open: map[int64]int{}}
	for range maxTunnelsPerSession {
		if !p.reserve(1) {
			t.Fatal("slot refused before limit")
		}
	}
	if p.reserve(1) || !p.reserve(2) {
		t.Fatal("wrong per-session slot limit")
	}
	p.release(1)
	if !p.reserve(1) {
		t.Fatal("closed slot was unavailable")
	}
}

func TestEgressWildcardRespectsRequestedAddressFamily(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "::"} {
		t.Run(host, func(t *testing.T) {
			listener, err := listenEgress(host, "0")
			if err != nil && host == "::" {
				t.Skipf("IPv6 unavailable: %v", err)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			address := listener.Addr().(*net.TCPAddr)
			if (address.IP.To4() != nil) != (host == "0.0.0.0") {
				t.Fatalf("%s listener bound %s", host, address)
			}
			other := "::1"
			if host == "::" {
				other = "127.0.0.1"
			}
			conn, err := net.DialTimeout("tcp", net.JoinHostPort(other, fmt.Sprint(address.Port)), time.Second)
			if err == nil {
				conn.Close()
				t.Fatalf("%s listener accepted the other address family", host)
			}
		})
	}
}
