package main

import (
	"context"
	"crypto/sha256"
	"io"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"
)

// A write failure can interrupt a read just as an old deadline expires.
// Stop must still win if the reader moves the deadline into the future.
type stopOnRenewal struct {
	net.Conn
	stop  chan struct{}
	calls int
}

func (c *stopOnRenewal) SetReadDeadline(deadline time.Time) error {
	c.calls++
	if c.calls == 2 {
		close(c.stop)
	}
	return c.Conn.SetReadDeadline(deadline)
}

func TestStopWinsDuringReadDeadlineRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, src := net.Pipe()
		defer src.Close()
		defer client.Close()
		observed := &stopOnRenewal{Conn: src, stop: make(chan struct{})}
		q := newTunnelQueue()
		go q.read(observed, src, time.Minute, observed.stop)
		synctest.Wait()
		time.Sleep(30 * time.Second)
		if _, err := io.WriteString(client, "data"); err != nil {
			t.Fatal(err)
		}
		b := <-q.ready
		q.lastWrite = time.Now()
		q.free <- b[:cap(b)]
		time.Sleep(30 * time.Second)
		synctest.Wait()
		select {
		case _, ok := <-q.ready:
			if ok || observed.calls != 2 {
				t.Fatal("unexpected queued read or renewal count")
			}
		default:
			t.Fatal("reader ignored stop during renewal")
		}
	})
}

func TestRevocationInterruptsStalledTunnelWrite(t *testing.T) {
	t.Run("during read", func(t *testing.T) { checkStalledRevocation(t, 0) })
	t.Run("during drain", func(t *testing.T) { checkStalledRevocation(t, 2*tunnelTimeout) })
}

func checkStalledRevocation(t *testing.T, stall time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		upstream, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		p := &egressProxy{
			grants: make(map[int64]*cachedGrant),
			open:   make(map[int64]int),
			ttl:    time.Second,
			lookup: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("192.0.0.9")}, nil
			},
			dial: func(context.Context, string, string) (net.Conn, error) { return upstream, nil },
		}
		ready := make(chan struct{})
		close(ready)
		setPolicy := func(allow bool) {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.grants[13] = &cachedGrant{
				digest: sha256.Sum256([]byte("token")), expires: time.Now().Add(time.Hour), ready: ready,
				grant: &egressGrant{Unrestricted: allow},
			}
		}
		setPolicy(true)
		done := make(chan struct{})
		go func() { defer close(done); p.handle(server) }()
		if _, err := io.WriteString(client, connectRequest("CONNECT", "packages.example:443", "token")); err != nil {
			t.Fatal(err)
		}
		const response = "HTTP/1.1 200 Connection Established\r\n\r\n"
		got := make([]byte, len(response))
		if _, err := io.ReadFull(client, got); err != nil || string(got) != response {
			t.Fatal(string(got), err)
		}
		if _, err := peer.Write(make([]byte, 4096)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.ReadFull(client, make([]byte, 4096)); err != nil {
			t.Fatal(err)
		}
		if _, err := peer.Write(make([]byte, 128<<10)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(stall)
		synctest.Wait()
		setPolicy(false)
		time.Sleep(p.ttl)
		synctest.Wait()
		select {
		case <-done:
			if len(p.open) != 0 {
				t.Fatal("tunnel slot retained")
			}
		default:
			t.Fatal("unread response blocked revocation")
		}
		for _, c := range []net.Conn{client, peer} {
			if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatal(n, err)
			}
		}
	})
}
