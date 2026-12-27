package main

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lib/pq"
)

func TestAuthCacheInvalidationDuringLookup(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		old, fresh := make(chan struct{}), make(chan struct{})
		releaseOld := sync.OnceFunc(func() { close(old) })
		releaseFresh := sync.OnceFunc(func() { close(fresh) })
		defer releaseOld()
		defer releaseFresh()
		var queries atomic.Int64
		a, _ := newTestKeyAdmission(t, func(context.Context, string) (int64, error) {
			if queries.Add(1) == 1 {
				<-old
				return 1, nil
			}
			<-fresh
			return 2, nil
		})
		results := make(chan int, 5)
		auth := func() {
			k, _, err := a.auth(t.Context(), "shared")
			if err != nil {
				t.Error(err)
			}
			results <- k.id
		}
		go auth() // Owner of the old query.
		synctest.Wait()
		go auth() // Waiter on the old query.
		synctest.Wait()
		a.keys.invalidate()
		synctest.Wait()
		if got := queries.Load(); got != 2 {
			t.Errorf("waiter did not start a fresh query after invalidation: %d reads", got)
		}
		go auth() // Request arriving after invalidation.
		synctest.Wait()
		releaseOld()
		synctest.Wait()
		go auth() // The obsolete completion must leave the new pending query intact.
		synctest.Wait()
		if len(results) != 0 {
			t.Errorf("%d callers used the obsolete result", len(results))
		}
		releaseFresh()
		synctest.Wait()
		auth() // Cached result.
		for range 5 {
			if id := <-results; id != 2 {
				t.Errorf("got key ID %d, want fresh ID 2", id)
			}
		}
		if got := queries.Load(); got != 2 {
			t.Errorf("got %d queries, want one per generation", got)
		}
	})
}

func cacheGeneration(c *authCache) <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.invalidated
}

func waitForCacheEvent(t *testing.T, event <-chan struct{}) {
	t.Helper()
	select {
	case <-event:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the auth cache listener")
	}
}

func TestAuthCacheListenerUnresponsiveOnStartup(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cache := newAuthCache()
	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.listen(ctx, fmt.Sprintf("postgres://fixture@%s/test?sslmode=disable", server.Addr()))
	}()
	conn, err := server.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reads := 0
	for range 2 {
		_, err := cache.lookup(ctx, "fixture", func(context.Context, string) (authMetadata, error) {
			reads++
			return authMetadata{id: 1}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if reads != 1 {
		t.Fatalf("got %d reads while waiting for LISTEN, want 1", reads)
	}
	cancel()
	waitForCacheEvent(t, done)
}

func TestAuthCachePostgresNotifications(t *testing.T) {
	dsn := os.Getenv("LOGOS_GATEWAY_TEST_DSN")
	if dsn == "" {
		t.Skip("set LOGOS_GATEWAY_TEST_DSN for the disposable listener integration test")
	}
	if strings.HasPrefix(dsn, "postgresql://") || strings.HasPrefix(dsn, "postgres://") {
		var err error
		dsn, err = pq.ParseURL(dsn)
		if err != nil {
			t.Fatal("invalid test PostgreSQL URL")
		}
	}
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	name := fmt.Sprintf("auth-cache-test-%d", time.Now().UnixNano())
	caches := [2]authCache{newAuthCache(), newAuthCache()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := range caches {
		ready, done := cacheGeneration(&caches[i]), make(chan struct{})
		go func() {
			defer close(done)
			caches[i].listen(ctx, fmt.Sprintf("%s application_name=%s-%d", dsn, name, i))
		}()
		t.Cleanup(func() { waitForCacheEvent(t, done) })
		waitForCacheEvent(t, ready)
	}

	data := 1
	lookup := func(context.Context, string) (authMetadata, error) { return authMetadata{id: data}, nil }
	check := func(want int) {
		t.Helper()
		for i := range caches {
			for _, key := range []string{"first", "second"} {
				v, err := caches[i].lookup(ctx, key, lookup)
				if err != nil || v.id != want {
					t.Fatalf("instance %d key %q: id=%d err=%v, want %d", i, key, v.id, err, want)
				}
			}
		}
	}
	notify := func() {
		t.Helper()
		first, second := cacheGeneration(&caches[0]), cacheGeneration(&caches[1])
		if _, err := db.ExecContext(ctx, "SELECT pg_notify($1, '')", authCacheChannel); err != nil {
			t.Fatal(err)
		}
		waitForCacheEvent(t, first)
		waitForCacheEvent(t, second)
	}
	check(1)
	data++
	notify()
	check(2)
	// Interrupt only this test's first subscriber and await lib/pq's reconnect.
	reconnected := cacheGeneration(&caches[0])
	var terminated bool
	err = db.QueryRowContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=current_database() AND application_name=$1", name+"-0").Scan(&terminated)
	if err != nil || !terminated {
		t.Fatalf("interrupting test subscriber: terminated=%t err=%v", terminated, err)
	}
	waitForCacheEvent(t, reconnected)
	data++
	notify()
	check(3)
}
