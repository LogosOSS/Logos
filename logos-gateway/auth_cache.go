package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cache only the database fields shared by requests. Each request owns its
// environment pointer, log-level overrides, request body and budget reservation.
type authMetadata struct {
	id, team, user int
	environment    sql.NullString
	level          string
	policy         admissionPolicy
}

func (m authMetadata) requestKey() gatewayKey {
	k := gatewayKey{id: m.id, team: m.team, user: m.user, level: m.level}
	if m.environment.Valid {
		k.environment = &m.environment.String
	}
	return k
}

type authLookup struct {
	meta     authMetadata
	expires  time.Time
	done     chan struct{}
	err      error
	canceled bool
}

type authCache struct {
	mu       sync.Mutex
	entries  map[[sha256.Size]byte]*authLookup
	pending  map[[sha256.Size]byte]*authLookup
	slots    [][sha256.Size]byte
	next     int
	ttl      time.Duration
	capacity int
}

func newAuthCache() authCache {
	seconds, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv("LOGOS_REF_CACHE_TTL_S")), 64)
	if err != nil || math.IsNaN(seconds) {
		seconds = 1
	}
	return authCache{
		entries:  make(map[[sha256.Size]byte]*authLookup),
		pending:  make(map[[sha256.Size]byte]*authLookup),
		ttl:      time.Duration(max(0, min(seconds, 1)) * float64(time.Second)),
		capacity: 1024,
	}
}

func (c *authCache) lookup(ctx context.Context, secret string, load func(context.Context, string) (authMetadata, error)) (authMetadata, error) {
	if c.ttl <= 0 || strings.HasPrefix(secret, "ac1.") || strings.HasPrefix(secret, "bc1.") {
		return load(ctx, secret)
	}
	digest := sha256.Sum256([]byte(secret))
	for {
		if err := ctx.Err(); err != nil {
			return authMetadata{}, err
		}
		f, owner := c.claim(digest)
		if f == nil {
			return load(ctx, secret)
		}
		if owner {
			f.meta, f.err = load(ctx, secret)
			c.finish(ctx, digest, f)
			return f.meta, f.err
		}
		select {
		case <-ctx.Done():
			return authMetadata{}, ctx.Err()
		case <-f.done:
		}
		// The caller that started the lookup might have disconnected. A
		// waiting request with time left may still authenticate independently.
		if f.canceled || (f.err == nil && !time.Now().Before(f.expires)) {
			continue
		}
		return f.meta, f.err
	}
}

// A full pending table leaves unrelated requests to use their normal database
// context. No cache lock is held during a lookup or while waiting for one.
func (c *authCache) claim(digest [sha256.Size]byte) (*authLookup, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if f := c.entries[digest]; f != nil && now.Before(f.expires) {
		return f, false
	}
	if f := c.pending[digest]; f != nil {
		return f, false
	}
	if len(c.pending) >= c.capacity {
		return nil, false
	}
	f := &authLookup{expires: now.Add(c.ttl), done: make(chan struct{})}
	c.pending[digest] = f
	return f, true
}

func (c *authCache) finish(ctx context.Context, digest [sha256.Size]byte, f *authLookup) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		// PostgreSQL may report query cancellation as a driver error.
		f.meta, f.err, f.canceled = authMetadata{}, err, true
	}
	if f.err == nil && time.Now().Before(f.expires) {
		c.store(digest, f)
	}
	delete(c.pending, digest)
	close(f.done)
}

// Fixed FIFO slots bound the number of successful credentials held per instance.
// Refreshing an existing digest reuses its slot.
func (c *authCache) store(digest [sha256.Size]byte, f *authLookup) {
	if _, exists := c.entries[digest]; !exists {
		if len(c.slots) < c.capacity {
			c.slots = append(c.slots, digest)
		} else {
			delete(c.entries, c.slots[c.next])
			c.slots[c.next] = digest
			c.next = (c.next + 1) % c.capacity
		}
	}
	c.entries[digest] = f
}
