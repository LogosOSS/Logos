package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// A client can finish its request and stop reading the response. A revoked
// grant must still interrupt both the direct writer and the fallback queue.
func TestRevokeStalledTCPReplyAfterHalfClose(t *testing.T) {
	t.Run("direct", func(t *testing.T) { checkRevokedReply(t, false) })
	t.Run("queued", func(t *testing.T) { checkRevokedReply(t, true) })
}

func checkRevokedReply(t *testing.T, queued bool) {
	t.Helper()
	var revoked, denied atomic.Bool
	proxy := setupGrantBroker(t, func(query string) any {
		if query != grantQuery(13, "secret") {
			return nil
		}
		if revoked.Load() {
			denied.Store(true)
			return nil
		}
		return sampleGrant()
	})
	proxy.ttl = 40 * time.Millisecond
	peer, upstream := tcpPair(t)
	client, server := tcpPair(t)
	if queued {
		for range cap(bulkThreads) {
			release := bindBulkThread(server)
			if release == nil {
				t.Fatal("missing thread slot")
			}
			defer release()
		}
	}
	occupied := len(bulkThreads)
	proxy.lookup = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	proxy.dial = func(context.Context, string, string) (net.Conn, error) { return upstream, nil }
	for _, conn := range []net.Conn{server, peer} {
		if err := conn.(*net.TCPConn).SetWriteBuffer(16 << 10); err != nil {
			t.Fatal(err)
		}
	}
	for _, conn := range []net.Conn{client, upstream} {
		if err := conn.(*net.TCPConn).SetReadBuffer(64 << 10); err != nil {
			t.Fatal(err)
		}
	}
	end := time.Now().Add(6 * time.Second)
	client.SetDeadline(end)
	peer.SetDeadline(end)
	done := make(chan struct{})
	go func() { defer close(done); proxy.handle(server) }()
	if _, err := io.WriteString(client, connectRequest("CONNECT", "packages.example:443", "secret")); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(client)
	for _, want := range []string{"HTTP/1.1 200 Connection Established\r\n", "\r\n"} {
		if line, err := reader.ReadString('\n'); err != nil || line != want {
			t.Fatalf("CONNECT: %q, %v", line, err)
		}
	}
	if err := client.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("upstream half close: %v", err)
	}
	sent := stallReply(t, peer, reader)
	if !queued && len(bulkThreads) != 1 {
		t.Fatal("direct path not active")
	}
	slots := func() int { proxy.mu.Lock(); defer proxy.mu.Unlock(); return proxy.open[13] }
	if slots() != 1 {
		t.Fatal("session released before revocation")
	}
	revoked.Store(true)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler did not return after revocation")
	}
	if !denied.Load() || slots() != 0 {
		t.Fatal("expected a denied renewal and a released session")
	}
	if err := <-sent; err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("stalled write was not interrupted by closure: %v", err)
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatalf("client did not receive EOF: %v", err)
	}
	for len(bulkThreads) != occupied && time.Now().Before(end) {
		time.Sleep(time.Millisecond)
	}
	if len(bulkThreads) != occupied {
		t.Fatal("bulk thread leaked")
	}
}

func stallReply(t *testing.T, peer net.Conn, reader io.Reader) <-chan error {
	t.Helper()
	payload := bytes.Repeat([]byte{0x16, 0x82, 0x3f, 0x14}, 1<<20)
	sent := make(chan error, 1)
	go func() { _, err := peer.Write(payload); sent <- err }()
	prefix := make([]byte, 64<<10)
	if _, err := io.ReadFull(reader, prefix); err != nil || !bytes.Equal(prefix, payload[:len(prefix)]) {
		t.Fatalf("missing response prefix: %v", err)
	}
	select {
	case err := <-sent:
		t.Fatalf("response write did not stall: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	return sent
}
