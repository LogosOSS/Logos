package main

import (
	"context"
	"log"
	"net"
	"time"

	"github.com/lib/pq"
)

const authCacheChannel = "logos_auth_cache_changed"

// lib/pq's listener can be awaiting the server handshake while holding its
// connection lock. Closing the socket on shutdown also unblocks that handshake.
type authListenerDialer struct{ ctx context.Context }

func (d authListenerDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialTimeout(network, address, 0)
}

func (d authListenerDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(d.ctx, func() { _ = conn.Close() })
	return authListenerConn{Conn: conn, stop: stop}, nil
}

type authListenerConn struct {
	net.Conn
	stop func() bool
}

func (c authListenerConn) Close() error {
	c.stop()
	return c.Conn.Close()
}

func (c *authCache) listen(ctx context.Context, dsn string) {
	if c.ttl <= 0 || ctx.Err() != nil {
		return
	}
	listener := pq.NewDialListener(authListenerDialer{ctx}, dsn, time.Second, 5*time.Second, nil)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer func() {
		if stop() {
			_ = listener.Close()
		}
	}()
	if err := listener.Listen(authCacheChannel); err != nil {
		if ctx.Err() == nil {
			log.Print("auth cache notifications unavailable; using TTL")
		}
		return
	}
	// Requests may have populated the cache before LISTEN took effect.
	c.invalidate()
	// lib/pq sends nil after re-subscribing. A reconnect and an ordinary
	// notification both invalidate all entries, irrespective of the payload.
	for range listener.Notify {
		c.invalidate()
	}
}
