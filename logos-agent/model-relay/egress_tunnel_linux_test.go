//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestKernelTunnelHalfCloseAndRevocation(t *testing.T) {
	for _, mode := range []string{"half close", "grant revoked"} {
		t.Run(mode, func(t *testing.T) {
			var grant atomic.Pointer[egressGrant]
			grant.Store(sampleGrant())
			proxy := setupEgress(t, &grant)
			proxy.ttl = 40 * time.Millisecond
			approved := netip.MustParseAddr("93.184.216.34")
			proxy.lookup = func(context.Context, string, string) ([]netip.Addr, error) { return []netip.Addr{approved}, nil }
			peer, target := tcpPair(t)
			proxy.dial = func(_ context.Context, network, addr string) (net.Conn, error) {
				if network != "tcp" || addr != net.JoinHostPort(approved.String(), "443") {
					t.Errorf("unexpected destination %q %q", network, addr)
				}
				return target, nil
			}
			client, server := tcpPair(t)
			done := make(chan struct{})
			go func() { defer close(done); proxy.handle(server) }()
			deadline := time.Now().Add(4 * time.Second)
			client.SetDeadline(deadline)
			peer.SetDeadline(deadline)
			if _, err := io.WriteString(client, connectRequest("CONNECT", "packages.example:443", "secret")+"data"); err != nil {
				t.Fatal(err)
			}
			reader := bufio.NewReader(client)
			status, err := reader.ReadString('\n')
			if err != nil || !strings.HasPrefix(status, "HTTP/1.1 200 ") {
				t.Fatalf("CONNECT: %q, %v", status, err)
			}
			if blank, err := reader.ReadString('\n'); err != nil || blank != "\r\n" {
				t.Fatalf("end of headers: %q %v", blank, err)
			}
			var head [4]byte
			if _, err := io.ReadFull(peer, head[:]); err != nil || string(head[:]) != "data" {
				t.Fatalf("buffered CONNECT data: %q, %v", head, err)
			}
			if mode == "grant revoked" {
				grant.Store(nil)
				if _, err := reader.ReadByte(); err != io.EOF {
					t.Fatalf("client after revocation: %v", err)
				}
				if _, err := peer.Read(head[:]); err != io.EOF {
					t.Fatalf("upstream after revocation: %v", err)
				}
			} else {
				if err := client.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				if _, err := peer.Read(head[:]); err != io.EOF {
					t.Fatalf("upstream half close: %v", err)
				}
				reply := bytes.Repeat([]byte("buffered reply"), 1<<17)
				finished := make(chan error, 1)
				go func() {
					_, err := io.Copy(peer, bytes.NewReader(reply))
					peer.(*net.TCPConn).CloseWrite()
					finished <- err
				}()
				got, err := io.ReadAll(reader)
				if err != nil || !bytes.Equal(got, reply) {
					t.Fatalf("partial reply: %d / %d, %v", len(got), len(reply), err)
				}
				if err := <-finished; err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("tunnel did not release its session slot")
			}
		})
	}
}
