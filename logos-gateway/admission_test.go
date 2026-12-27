package main

import (
	"bufio"
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBudgetRefreshKeepsCommittedReservation(t *testing.T) {
	cache := budgetCache{entries: map[budgetKey]*budgetEntry{}, ttl: time.Minute, maxStale: 2 * time.Minute}
	k := budgetKey{scope: "usage-key", id: 501, month: "2026-11"}
	run := func(ctx context.Context) (budgetValue, error) {
		v := budgetValue{}
		v.amount.Valid = true
		v.amount.Int64 = 20
		return v, nil
	}
	initial, err := cache.get(t.Context(), k, run)
	if err != nil || initial.amount.Int64 != 20 {
		t.Fatalf("initial snapshot %v, %v", initial, err)
	}
	// Force the fresh/stale boundary without sleeping. Hold the replacement DB read open.
	cache.mu.Lock()
	cache.entries[k].loaded = time.Now().Add(-70 * time.Second)
	cache.mu.Unlock()
	started := make(chan struct{})
	release := make(chan struct{})
	stale, err := cache.get(t.Context(), k, func(ctx context.Context) (budgetValue, error) {
		close(started)
		<-release
		return run(ctx)
	})
	if err != nil || stale.amount.Int64 != 20 {
		t.Fatalf("stale snapshot %v, %v", stale, err)
	}
	<-started
	(budgetReservation{month: k.month, key: k.id}).note(&cache, 7)
	cache.mu.Lock()
	done := cache.entries[k].flight.done
	cache.mu.Unlock()
	inside, err := cache.get(t.Context(), k, run)
	if err != nil || inside.amount.Int64 != 27 {
		t.Fatalf("locally admitted spend was lost: %v", inside)
	}
	close(release)
	<-done
	current, err := cache.get(t.Context(), k, run)
	if err != nil || current.amount.Int64 != 27 {
		t.Fatalf("refresh lost reservation: %v, %v", current, err)
	}
	// The next non-overlapping refresh can correct an overestimate.
	cache.mu.Lock()
	cache.entries[k].loaded = time.Time{}
	cache.mu.Unlock()
	reloaded, err := cache.get(t.Context(), k, run)
	if err != nil || reloaded.amount.Int64 != 20 {
		t.Fatalf("refresh retained stale spend: %v, %v", reloaded, err)
	}
}

func TestBudgetSlicesDeveloperSpend(t *testing.T) {
	cases := []struct {
		scope, clause   string
		provider, nargs int
	}{
		{"usage-key", "le.api_key_id=$1", 0, 2},
		{"usage-provider", "le.provider_id=$3", 501, 3},
		{"usage-default", "le.provider_id NOT IN", 0, 2},
	}
	for _, c := range cases {
		q, args, err := spendQuery(budgetKey{scope: c.scope, id: 501, provider: c.provider, month: "2026-11-01T00:00:00Z"})
		if err != nil || strings.Count(q, c.clause) != 3 || len(args) != c.nargs || !strings.Contains(q, "log_entry_cost") || !strings.Contains(q, "le.result_status IS NULL") {
			t.Fatalf("spend query for %s did not include each ledger population", c.scope)
		}
	}
}

func readRedisArgs(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	parts, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return nil, err
	}
	var args []string
	for range parts {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		size, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(header, "$")))
		if err != nil {
			return nil, err
		}
		b := make([]byte, size+2)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		args = append(args, string(b[:size]))
	}
	return args, nil
}

func TestRateLimitSharesReleaseScriptAndHandlesMissingSHA(t *testing.T) {
	// A real RESP exchange over an in-memory transport also checks the pooled connection path.
	client, server := net.Pipe()
	defer server.Close()
	store := rateStore{idle: make(chan net.Conn, 1)}
	store.idle <- client
	issue := make(chan error, 1)
	go func() {
		r := bufio.NewReader(server)
		for i, command := range []string{"EVALSHA", "EVAL", "EVALSHA"} {
			args, err := readRedisArgs(r)
			if err != nil {
				issue <- err
				return
			}
			if len(args) != 11 || args[0] != command || strings.Join(args[2:10], " ") != "3 gw:rpm:501 gw:tpm:501 gw:tpm:sum:501 60000 100 200 8" {
				issue <- fmt.Errorf("invalid command envelope or limits")
				return
			}
			if _, err := hex.DecodeString(args[10]); err != nil || len(args[10]) != 32 {
				issue <- fmt.Errorf("invalid claim member")
				return
			}
			if args[0] == "EVAL" && args[1] != rateScript || args[0] == "EVALSHA" && args[1] != fmt.Sprintf("%x", sha1.Sum([]byte(rateScript))) {
				issue <- fmt.Errorf("unexpected script")
				return
			}
			reply := []string{"-NOSCRIPT missing\r\n", ":1\r\n", ":-1\r\n"}[i]
			if _, err = io.WriteString(server, reply); err != nil {
				issue <- err
				return
			}
		}
		issue <- nil
	}()
	for _, want := range []int{1, -1} {
		got, err := store.claim(t.Context(), 501, 100, 200, 32)
		if err != nil || got != want {
			t.Fatalf("claim: %v, %v", got, err)
		}
	}
	if err := <-issue; err != nil {
		t.Fatal(err)
	}
	(<-store.idle).Close()
}

func TestRateStoreAuthenticatesNewConnections(t *testing.T) {
	for _, tc := range []struct {
		name, username, reply string
	}{
		{"password", "", "+OK"},
		{"ACL user", "gateway", "+OK"},
		{"rejected credentials", "gateway", "-WRONGPASS invalid credentials"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			store := rateStore{address: listener.Addr().String(), username: tc.username, password: "synthetic-secret", idle: make(chan net.Conn, 1)}
			complete := make(chan error, 1)
			go func() {
				complete <- func() error {
					conn, err := listener.Accept()
					if err != nil {
						return err
					}
					defer conn.Close()
					if err := conn.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
						return err
					}
					reader := bufio.NewReader(conn)
					cmd, err := readRedisArgs(reader)
					want := []string{"AUTH"}
					if tc.username != "" {
						want = append(want, tc.username)
					}
					want = append(want, store.password)
					if err != nil || !slices.Equal(cmd, want) {
						return fmt.Errorf("unexpected AUTH exchange: %v", err)
					}
					if _, err := fmt.Fprint(conn, tc.reply+"\r\n"); err != nil || tc.reply != "+OK" {
						return err
					}
					// On the second claim the pooled connection is already authenticated.
					for range 2 {
						cmd, err := readRedisArgs(reader)
						if err != nil || len(cmd) == 0 || cmd[0] != "EVALSHA" {
							return fmt.Errorf("missing authenticated rate check: %v", err)
						}
						if _, err := io.WriteString(conn, ":1\r\n"); err != nil {
							return err
						}
					}
					return nil
				}()
			}()
			claim, err := store.claim(t.Context(), 1, 1, 0, 0)
			if tc.reply == "+OK" {
				if err != nil || claim != 1 {
					t.Fatalf("first claim %d: %v", claim, err)
				}
				if claim, err = store.claim(t.Context(), 1, 1, 0, 0); err != nil || claim != 1 {
					t.Fatalf("reused claim %d: %v", claim, err)
				}
				(<-store.idle).Close()
			} else if err == nil || strings.Contains(err.Error(), store.password) {
				t.Fatal("expected a redacted authentication failure")
			}
			if err := <-complete; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWarmBudgetPolicyMatrix(t *testing.T) {
	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	amount := func(n int64) budgetValue {
		return budgetValue{present: true, amount: sql.NullInt64{Int64: n, Valid: true}}
	}
	unlimited := budgetValue{present: true}
	noOverride := budgetValue{}
	for _, c := range []struct {
		name, kind               string
		teamLimit, providerLimit budgetValue
		keyUsed, teamUsed        int64
		status                   int
	}{
		{"application below cap", "application", amount(0), noOverride, 99, 1000, 0},
		{"application at cap", "application", unlimited, noOverride, 100, 0, 402},
		{"zero team cap blocks first request", "developer", amount(0), noOverride, 0, 0, 402},
		{"unlimited team budget", "developer", unlimited, noOverride, 0, 1000, 0},
		{"developer below team cap", "developer", amount(100), noOverride, 0, 99, 0},
		{"developer at team cap", "developer", amount(100), noOverride, 0, 100, 402},
		{"developer uses provider bucket", "developer", amount(0), amount(100), 0, 99, 0},
		{"developer meets provider cap", "developer", unlimited, amount(100), 0, 100, 402},
		{"zero provider cap blocks first request", "developer", unlimited, amount(0), 0, 0, 402},
		{"sponsored provider, personal cap", "developer", amount(0), unlimited, 100, 999, 402},
		{"sponsored provider, scoped exemption", "developer", amount(0), unlimited, 0, 999, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newAdmission(nil, "")
			a.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
			add := func(k budgetKey, v budgetValue) {
				a.snapshots.entries[k] = &budgetEntry{value: v, loaded: time.Now()}
			}
			add(budgetKey{scope: "limit-key", id: 501}, amount(100))
			add(budgetKey{scope: "limit-team", id: 551}, c.teamLimit)
			add(budgetKey{scope: "limit-provider", id: 551, provider: 502}, c.providerLimit)
			add(budgetKey{scope: "usage-key", id: 501, month: month}, amount(c.keyUsed))
			add(budgetKey{scope: "usage-default", id: 551, month: month}, amount(c.teamUsed))
			add(budgetKey{scope: "usage-provider", id: 551, provider: 502, month: month}, amount(c.teamUsed))
			_, failure := a.check(t.Context(), gatewayKey{id: 501, team: 551}, admissionPolicy{kind: c.kind}, deployment{provider: 502}, 100)
			code := 0
			if failure != nil {
				code = failure.status
			}
			if code != c.status {
				t.Fatalf("status %d, want %d", code, c.status)
			}
		})
	}
}
