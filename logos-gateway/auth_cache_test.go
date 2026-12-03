package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Count executions of the real prepared auth statement independently of cache internals.
type cacheLookupDB struct {
	authDB
	reads  atomic.Int64
	lookup func(context.Context, string) (int64, error)
}

func (d *cacheLookupDB) Connect(context.Context) (driver.Conn, error) { return d, nil }
func (d *cacheLookupDB) Prepare(string) (driver.Stmt, error)          { return d, nil }
func (d *cacheLookupDB) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	d.reads.Add(1)
	key := args[0].Value.(string)
	id, err := d.lookup(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return emptyAuthRows{}, nil
	}
	if err != nil {
		return nil, err
	}
	return &activeKeyRow{key: key, id: id}, nil
}

type activeKeyRow struct {
	emptyAuthRows
	key string
	id  int64
}

func (r *activeKeyRow) Next(dst []driver.Value) error {
	if r.id == 0 {
		return io.EOF
	}
	copy(dst, []driver.Value{r.id, r.key, "fixture", "application", int64(2), int64(3), "test", false, `{"cloud_rpm_limit":11}`, nil, "FULL", int64(7), int64(90)})
	r.id = 0
	return nil
}

func newTestKeyAdmission(t *testing.T, lookup func(context.Context, string) (int64, error)) (*admission, *cacheLookupDB) {
	t.Helper()
	stub := &cacheLookupDB{lookup: lookup}
	db := sql.OpenDB(stub)
	t.Cleanup(func() { db.Close() })
	a := newAdmission(db, "")
	stmt, err := db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stmt.Close() })
	a.keyStatement = stmt
	return a, stub
}

func TestAuthCacheCoalescesOnlyMatchingKeys(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		blocked := make(chan struct{})
		release := sync.OnceFunc(func() { close(blocked) })
		defer release()
		a, db := newTestKeyAdmission(t, func(ctx context.Context, key string) (int64, error) {
			if key == "independent" {
				return 2, nil
			}
			select {
			case <-blocked:
				return 1, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		})
		const n = 12
		type result struct {
			key    gatewayKey
			policy admissionPolicy
			err    error
		}
		done := make(chan result, n)
		for range n {
			go func() { k, p, err := a.auth(t.Context(), "shared"); done <- result{k, p, err} }()
		}
		synctest.Wait()
		if calls := db.reads.Load(); calls != 1 {
			t.Fatalf("concurrent requests made %d SQL queries; want 1", calls)
		}

		other := make(chan result, 1)
		go func() { k, p, err := a.auth(t.Context(), "independent"); other <- result{k, p, err} }()
		synctest.Wait()
		select {
		case got := <-other:
			if got.err != nil || got.key.id != 2 {
				t.Fatalf("independent key: %+v", got)
			}
		default:
			t.Fatal("independent key waited for the blocked query")
		}

		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() { _, _, err := a.auth(ctx, "shared"); canceled <- err }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		select {
		case err := <-canceled:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("waiter cancellation: %v", err)
			}
		default:
			t.Fatal("canceled waiter still blocked")
		}
		release()
		for range n {
			got := <-done
			if got.err != nil || got.key.id != 1 || got.key.team != 2 || got.key.user != 3 || got.key.level != "FULL" ||
				got.key.environment == nil || *got.key.environment != "test" || got.policy != (admissionPolicy{kind: "application", rpm: 11, tpm: 90}) {
				t.Fatalf("shared auth metadata: %+v", got)
			}
		}
		if calls := db.reads.Load(); calls != 2 {
			t.Fatalf("received %d SQL queries for two keys", calls)
		}
	})
}

func TestAuthCacheRotationAndDeactivation(t *testing.T) {
	for _, test := range []struct {
		env string
		ttl time.Duration
	}{{"60", time.Second}, {"0.25", 250 * time.Millisecond}, {"0", 0}} {
		t.Run(test.env, func(t *testing.T) {
			t.Setenv("LOGOS_REF_CACHE_TTL_S", test.env)
			synctest.Test(t, func(t *testing.T) {
				active := "old"
				a, db := newTestKeyAdmission(t, func(_ context.Context, key string) (int64, error) {
					if key != active {
						return 0, sql.ErrNoRows
					}
					return 5, nil
				})
				check := func(key string, want error) {
					t.Helper()
					k, _, err := a.auth(t.Context(), key)
					if !errors.Is(err, want) || (want == nil && k.id != 5) {
						t.Fatalf("key %q: id=%d err=%v; want %v", key, k.id, err, want)
					}
				}
				check("old", nil)
				check("new", sql.ErrNoRows)
				active = "new"
				check("new", nil)
				active = ""
				if test.ttl > 0 {
					time.Sleep(test.ttl - time.Nanosecond)
					check("old", nil)
					check("new", nil)
					if db.reads.Load() != 3 {
						t.Fatalf("cache misses before expiry: %d reads", db.reads.Load())
					}
					time.Sleep(time.Nanosecond)
				}
				check("old", sql.ErrNoRows)
				check("new", sql.ErrNoRows)
				if db.reads.Load() != 5 {
					t.Fatalf("unexpected reads after rotation and deactivation: %d", db.reads.Load())
				}
			})
		})
	}
}

func TestAuthCacheTTLStartsBeforeLookup(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "5")
	synctest.Test(t, func(t *testing.T) {
		active := true
		a, db := newTestKeyAdmission(t, func(_ context.Context, _ string) (int64, error) {
			if !active {
				return 0, sql.ErrNoRows
			}
			time.Sleep(750 * time.Millisecond)
			return 5, nil
		})
		if _, _, err := a.auth(t.Context(), "slow"); err != nil {
			t.Fatal(err)
		}
		active = false
		time.Sleep(249 * time.Millisecond)
		if _, _, err := a.auth(t.Context(), "slow"); err != nil {
			t.Fatalf("before expiry: %v", err)
		}
		time.Sleep(time.Millisecond)
		if _, _, err := a.auth(t.Context(), "slow"); !errors.Is(err, sql.ErrNoRows) || db.reads.Load() != 2 {
			t.Fatalf("at expiry: %v (%d reads)", err, db.reads.Load())
		}
	})
}

func TestAuthCacheSlowLookupAllowsParallelFreshReads(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		first, fresh := make(chan struct{}), make(chan struct{})
		releaseFirst := sync.OnceFunc(func() { close(first) })
		releaseFresh := sync.OnceFunc(func() { close(fresh) })
		defer releaseFirst()
		defer releaseFresh()
		var started atomic.Bool
		a, db := newTestKeyAdmission(t, func(context.Context, string) (int64, error) {
			if started.CompareAndSwap(false, true) {
				<-first
				return 1, nil
			}
			<-fresh
			return 2, nil
		})
		const waiters = 3
		results := make(chan int, 1+waiters+1)
		authenticate := func() {
			key, _, err := a.auth(t.Context(), "shared")
			if err != nil {
				t.Errorf("auth: %v", err)
			}
			results <- key.id
		}
		go authenticate()
		synctest.Wait()
		for range waiters {
			go authenticate()
		}
		synctest.Wait()
		if got := db.reads.Load(); got != 1 {
			t.Fatalf("concurrent SQL reads before expiry: %d; want 1", got)
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()
		before := db.reads.Load()
		go authenticate()
		synctest.Wait()
		if db.reads.Load() != before+1 {
			t.Error("request arriving after expiry waited for the old SQL read")
		}
		releaseFirst()
		synctest.Wait()
		if id := <-results; id != 1 {
			t.Fatalf("first caller got key ID %d; want 1", id)
		}
		if got := db.reads.Load() - 1; got != waiters+1 {
			t.Errorf("%d fresh SQL reads started while blocked; want %d", got, waiters+1)
		}
		releaseFresh()
		for range waiters + 1 {
			if id := <-results; id != 2 {
				t.Errorf("waiting caller got key ID %d; want the fresh ID 2", id)
			}
		}
	})
}

func TestAuthCacheWaiterRecoversWhenInitiatorCancels(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var first atomic.Bool
		a, db := newTestKeyAdmission(t, func(ctx context.Context, _ string) (int64, error) {
			if first.CompareAndSwap(false, true) {
				<-ctx.Done()
				return 0, ctx.Err()
			}
			return 5, nil
		})
		load := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, _, err := a.auth(ctx, "shared")
				done <- err
			}()
			return done
		}
		leader := load(ctx)
		synctest.Wait()
		follower := load(t.Context())
		synctest.Wait()
		if got := db.reads.Load(); got != 1 {
			t.Fatalf("concurrent SQL reads before cancellation: %d", got)
		}
		cancel()
		if err := <-leader; !errors.Is(err, context.Canceled) {
			t.Fatalf("initiator: %v", err)
		}
		if err := <-follower; err != nil {
			t.Fatalf("waiting caller: %v", err)
		}
		if _, _, err := a.auth(t.Context(), "shared"); err != nil || db.reads.Load() != 2 {
			t.Fatalf("retried result: %v (%d reads)", err, db.reads.Load())
		}
	})
}

func TestAuthCacheScopedKeysAlwaysQueryDatabase(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		a, db := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 7, nil })
		for _, key := range []string{"ac1.fixture", "bc1.fixture"} {
			for range 2 {
				if _, _, err := a.auth(t.Context(), key); err != nil {
					t.Fatal(err)
				}
			}
		}
		if got := db.reads.Load(); got != 4 {
			t.Fatalf("4 scoped lookups made %d SQL queries", got)
		}
	})
}

func TestAuthCacheOwnsRequestMetadata(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		a, db := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 5, nil })
		first, _, err := a.auth(t.Context(), "shared")
		if err != nil || first.environment == nil {
			t.Fatalf("first request: environment=%v err=%v", first.environment, err)
		}
		*first.environment = "request override"
		next, _, err := a.auth(t.Context(), "shared")
		if err != nil || next.environment == nil || *next.environment != "test" || db.reads.Load() != 1 {
			t.Fatalf("later request: %+v err=%v (%d reads)", next, err, db.reads.Load())
		}
	})
}

func TestAuthCacheDoesNotCacheDatabaseErrorsOrMisses(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	errDB := errors.New("temporary database error")
	synctest.Test(t, func(t *testing.T) {
		var response error
		a, db := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 9, response })
		for _, want := range []error{errDB, sql.ErrNoRows, sql.ErrNoRows, nil} {
			response = want
			k, _, err := a.auth(t.Context(), "new-key")
			if !errors.Is(err, want) || want == nil && k.id != 9 {
				t.Fatalf("expected %v, got id=%d err=%v", want, k.id, err)
			}
		}
		response = errDB
		if _, _, err := a.auth(t.Context(), "new-key"); err != nil || db.reads.Load() != 4 {
			t.Fatalf("positive hit: %v (%d SQL queries)", err, db.reads.Load())
		}
		time.Sleep(time.Second)
		if _, _, err := a.auth(t.Context(), "new-key"); !errors.Is(err, errDB) || db.reads.Load() != 5 {
			t.Fatalf("expired entry after database failure: %v (%d SQL queries)", err, db.reads.Load())
		}
	})
}

func TestAuthCacheBoundsPositiveEntries(t *testing.T) {
	t.Setenv("LOGOS_REF_CACHE_TTL_S", "1")
	synctest.Test(t, func(t *testing.T) {
		a, db := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 5, nil })
		a.keys.capacity = 2
		for range 2 {
			for i := range 3 {
				if _, _, err := a.auth(t.Context(), strconv.Itoa(i)); err != nil {
					t.Fatal(err)
				}
			}
		}
		if db.reads.Load() < 4 {
			t.Fatalf("capacity two retained all three keys: %d reads", db.reads.Load())
		}
	})
}
