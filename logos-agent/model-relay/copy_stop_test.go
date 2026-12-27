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

type activeTunnel struct {
	proxy        *egressProxy
	client, peer net.Conn
	done         <-chan struct{}
}

// Install the policy another connection is refreshing for this session.
// A non-nil pending channel holds back the broker reply.
func (a *activeTunnel) policy(allow bool, lifetime time.Duration, pending chan struct{}) {
	if pending == nil {
		pending = make(chan struct{})
		close(pending)
	}
	a.proxy.mu.Lock()
	defer a.proxy.mu.Unlock()
	a.proxy.grants[13] = &cachedGrant{
		digest: sha256.Sum256([]byte("token")), expires: time.Now().Add(lifetime), ready: pending,
		grant: &egressGrant{Unrestricted: allow},
	}
}

func openActiveTunnel(t *testing.T, lifetime time.Duration) *activeTunnel {
	t.Helper()
	client, server := net.Pipe()
	upstream, peer := net.Pipe()
	t.Cleanup(func() { client.Close() })
	t.Cleanup(func() { peer.Close() })
	p := &egressProxy{
		grants: make(map[int64]*cachedGrant),
		open:   make(map[int64]int),
		ttl:    time.Second,
		lookup: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("192.0.0.9")}, nil
		},
		dial: func(context.Context, string, string) (net.Conn, error) { return upstream, nil },
	}

	a := &activeTunnel{proxy: p, client: client, peer: peer}
	a.policy(true, lifetime, nil)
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

	a.done = done
	synctest.Wait()
	return a
}

func (a *activeTunnel) assertReleased(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case <-a.done:
		if len(a.proxy.open) != 0 {
			t.Fatal("tunnel slot retained")
		}
	default:
		t.Fatal("tunnel handler still waiting")
	}
}

func TestTunnelRechecksSharedGrantAtExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// This tunnel joins halfway through an existing one-second grant.
		a := openActiveTunnel(t, 500*time.Millisecond)
		time.Sleep(400 * time.Millisecond)
		// Another tunnel has already refreshed the policy.
		a.policy(true, a.proxy.ttl, nil)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		time.Sleep(600 * time.Millisecond)
		synctest.Wait()
		select {
		case <-a.done:
			t.Fatal("valid renewal closed the tunnel")
		default:
		}
		// The next check belongs at 1.4 s, not 2 s after CONNECT.
		a.policy(false, a.proxy.ttl, nil)
		time.Sleep(300 * time.Millisecond)
		a.assertReleased(t)
	})
}

func TestClosedTunnelReleasesSlotDuringSharedGrantLookup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := openActiveTunnel(t, time.Second)
		pending := make(chan struct{})
		defer close(pending)
		time.Sleep(900 * time.Millisecond)
		a.policy(true, a.proxy.ttl, pending)
		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		a.client.Close()
		a.peer.Close()
		a.assertReleased(t)
	})
}

func checkStalledRevocation(t *testing.T, stall time.Duration) {
	synctest.Test(t, func(t *testing.T) {
		a := openActiveTunnel(t, time.Hour)
		client, peer := a.client, a.peer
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
		select {
		case <-a.done:
			t.Fatal("tunnel closed before the grant was revoked")
		default:
		}
		a.policy(false, time.Hour, nil)
		time.Sleep(a.proxy.ttl)
		a.assertReleased(t)
		for _, c := range []net.Conn{client, peer} {
			if n, err := c.Read(make([]byte, 1)); n != 0 || err != io.EOF {
				t.Fatal(n, err)
			}
		}
	})
}

func TestStalledReplyGetsFullIdlePeriodAfterDraining(t *testing.T) {
	for _, tc := range []struct {
		name  string
		first int
	}{{"direct", 16}, {"queued", 4096}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := openActiveTunnel(t, time.Hour)
				if _, err := a.peer.Write(make([]byte, tc.first)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.ReadFull(a.client, make([]byte, tc.first)); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(a.peer, "tail"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				// The request direction goes idle while the reply is blocked.
				time.Sleep(2 * tunnelTimeout)
				synctest.Wait()
				var tail [4]byte
				if _, err := io.ReadFull(a.client, tail[:]); err != nil || string(tail[:]) != "tail" {
					t.Fatalf("lost pending reply: %q, %v", tail, err)
				}
				synctest.Wait()
				start := time.Now()
				select {
				case <-a.done:
				case <-time.After(tunnelTimeout + time.Second):
					t.Fatal("tunnel outlived both idle directions")
				}
				if elapsed := time.Since(start); elapsed != tunnelTimeout {
					t.Fatalf("idle time after reply drained: %v", elapsed)
				}
				a.assertReleased(t)
			})
		})
	}
}
