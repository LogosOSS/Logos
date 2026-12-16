package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/big"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type admissionPolicy struct {
	kind     string
	rpm, tpm int
}

type admissionFailure struct {
	status  int
	message string
	cause   error
}

func (e *admissionFailure) Error() string {
	if e.cause != nil {
		return e.message + ": " + e.cause.Error()
	}
	return e.message
}

type admission struct {
	keyStatement *sql.Stmt
	keys         authCache
	db           *sql.DB
	redis        *rateStore
	caps         providerCaps
	config       accountingConfig
	snapshots    budgetCache
}

func newAdmission(db *sql.DB, addr string) *admission {
	config := loadAccountingConfig()
	password := os.Getenv("REDIS_PASSWORD")
	if explicit := os.Getenv("GO_GATEWAY_REDIS_PASSWORD"); explicit != "" {
		password = explicit
	}
	return &admission{db: db, keys: newAuthCache(), config: config, redis: &rateStore{address: addr, password: password, username: os.Getenv("REDIS_USERNAME"), tlsEnabled: strings.EqualFold(os.Getenv("GO_GATEWAY_REDIS_TLS"), "true"), idle: make(chan net.Conn, 16)}, snapshots: budgetCache{entries: make(map[budgetKey]*budgetEntry), ttl: config.cacheTTL, maxStale: config.cacheStale}}
}

func (a *admission) auth(ctx context.Context, secret string) (gatewayKey, admissionPolicy, error) {
	if secret == "" {
		return gatewayKey{}, admissionPolicy{}, sql.ErrNoRows
	}
	meta, err := a.keys.lookup(ctx, secret, a.readAuth)
	return meta.requestKey(), meta.policy, err
}

func (a *admission) readAuth(ctx context.Context, secret string) (authMetadata, error) {
	var meta authMetadata
	var keyValue, name, kind, settings, level sql.NullString
	var team, user, priority, rpm, tpm sql.NullInt64
	var custom sql.NullBool
	err := a.keyStatement.QueryRowContext(ctx, secret).Scan(&meta.id, &keyValue, &name, &kind, &team, &user, &meta.environment, &custom, &settings, &priority, &level, &rpm, &tpm)
	if err != nil {
		return authMetadata{}, err
	}
	meta.team, meta.user = int(team.Int64), int(user.Int64)
	meta.level = "BILLING"
	if level.Valid {
		meta.level = strings.ToUpper(level.String)
	}
	meta.policy.kind = kind.String
	meta.policy.rpm, meta.policy.tpm = resolveQuotas(settings.String, rpm.Int64, tpm.Int64)
	return meta, nil
}

// Jackson's integer conversion uses the low 32 bits of integral JSON and
// narrows floating point values toward zero. Non-numeric overrides are ignored.
func jsonLimit(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || !(raw[0] == '-' || raw[0] >= '0' && raw[0] <= '9') {
		return 0, false
	}
	if n, err := strconv.ParseInt(string(raw), 10, 64); err == nil {
		return int(int32(n)), true
	}
	if !bytes.ContainsAny(raw, ".eE") {
		n, ok := new(big.Int).SetString(string(raw), 10)
		if !ok {
			return 0, false
		}
		return int(int32(n.Int64())), true
	}
	n, err := strconv.ParseFloat(string(raw), 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return 0, false
	}
	return int(max(float64(math.MinInt32), min(float64(math.MaxInt32), n))), true
}

func resolveQuotas(raw string, defaultRPM, defaultTPM int64) (int, int) {
	var fields map[string]json.RawMessage
	_ = json.Unmarshal([]byte(raw), &fields)
	limit := func(key string, def int64) int {
		if n, ok := jsonLimit(fields["cloud_"+key]); ok {
			return n
		}
		if n, ok := jsonLimit(fields[key]); ok {
			return n
		}
		return int(def)
	}
	return limit("rpm_limit", defaultRPM), limit("tpm_limit", defaultTPM)
}
func effectiveLogLevel(h http.Header, defaultLevel string) string {
	raw, present := h["Logos-Logging"]
	if !present {
		raw = h["Logos_logging"]
	}
	if len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		if strings.EqualFold(defaultLevel, "FULL") {
			return "FULL"
		}
		return "BILLING"
	}
	switch strings.ToUpper(strings.TrimSpace(raw[0])) {
	case "YES", "FULL":
		return "FULL"
	}
	return "BILLING"
}

type budgetKey struct {
	scope        string
	id, provider int
	month        string
}
type budgetValue struct {
	amount  sql.NullInt64
	present bool
}
type budgetLoad struct {
	done   chan struct{}
	err    error
	bumped int64
}
type budgetEntry struct {
	value  budgetValue
	loaded time.Time
	flight *budgetLoad
}
type budgetCache struct {
	mu            sync.Mutex
	entries       map[budgetKey]*budgetEntry
	ttl, maxStale time.Duration
}

func (c *budgetCache) get(ctx context.Context, k budgetKey, load func(context.Context) (budgetValue, error)) (budgetValue, error) {
	if c.ttl <= 0 {
		return load(ctx)
	}
	c.mu.Lock()
	e := c.entries[k]
	if e == nil {
		e = &budgetEntry{}
		c.entries[k] = e
	}
	age := time.Since(e.loaded)
	if !e.loaded.IsZero() && age < c.ttl {
		v := e.value
		c.mu.Unlock()
		return v, nil
	}
	stale := !e.loaded.IsZero() && age < c.maxStale
	f := e.flight
	if f == nil {
		f = &budgetLoad{done: make(chan struct{})}
		e.flight = f
		refresh := func() {
			queryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			v, err := load(queryCtx)
			cancel()
			c.mu.Lock()
			if err == nil {
				if v.amount.Valid {
					v.amount.Int64 += f.bumped
				}
				e.value = v
				e.loaded = time.Now()
			}
			f.err = err
			e.flight = nil
			close(f.done)
			c.mu.Unlock()
		}
		// The first request waits on a single refresh. Stale readers can use their current snapshot.
		go refresh()
	}
	v := e.value
	c.mu.Unlock()
	if stale {
		return v, nil
	}
	select {
	case <-ctx.Done():
		return budgetValue{}, ctx.Err()
	case <-f.done:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return e.value, f.err
}

// Eviction runs outside the admission path. A refresh and its queued reservation
// increments keep ownership of their entry until the new snapshot is installed.
func (c *budgetCache) prune() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) < 4096 {
		return
	}
	for key, old := range c.entries {
		if old.flight == nil && time.Since(old.loaded) >= c.maxStale {
			delete(c.entries, key)
		}
	}
}

func (c *budgetCache) bump(key budgetKey, amount int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.entries[key]; e != nil {
		if e.value.amount.Valid {
			e.value.amount.Int64 += amount
		}
		if e.flight != nil {
			e.flight.bumped += amount
		}
	}
}

func (a *admission) limit(ctx context.Context, k budgetKey) (budgetValue, error) {
	return a.snapshots.get(ctx, k, func(ctx context.Context) (budgetValue, error) {
		var r *sql.Row
		switch k.scope {
		case "limit-key":
			r = a.db.QueryRowContext(ctx, `SELECT coalesce((ak.settings->>'budget_limit_micro_cents')::bigint,t.default_monthly_budget_micro_cents) FROM api_keys ak LEFT JOIN teams t ON t.id=ak.team_id WHERE ak.id=$1`, k.id)
		case "limit-team":
			r = a.db.QueryRowContext(ctx, `SELECT team_monthly_budget_micro_cents FROM teams WHERE id=$1`, k.id)
		case "limit-provider":
			r = a.db.QueryRowContext(ctx, `SELECT monthly_budget_micro_cents FROM team_provider_budgets WHERE team_id=$1 AND provider_id=$2`, k.id, k.provider)
		default:
			return budgetValue{}, errors.New("invalid limit scope")
		}
		var v budgetValue
		err := r.Scan(&v.amount)
		if errors.Is(err, sql.ErrNoRows) {
			return v, nil
		}
		v.present = err == nil
		return v, err
	})
}

const monthFilter = `le.timestamp_request >= $2::timestamptz AND le.timestamp_request < (($2::timestamptz AT TIME ZONE 'UTC' + interval '1 month') AT TIME ZONE 'UTC')`

func spendQuery(k budgetKey) (string, []any, error) {
	filter := "le.api_key_id=$1"
	args := []any{k.id, k.month}
	if k.scope == "usage-default" || k.scope == "usage-provider" {
		filter = `le.api_key_id=ANY(ARRAY(SELECT id FROM api_keys WHERE team_id=$1 AND key_type='developer'))`
		if k.scope == "usage-provider" {
			filter += " AND le.provider_id=$3"
			args = append(args, k.provider)
		} else {
			filter += ` AND (le.provider_id IS NULL OR le.provider_id NOT IN (SELECT provider_id FROM team_provider_budgets WHERE team_id=$1))`
		}
	} else if k.scope != "usage-key" {
		return "", nil, errors.New("invalid usage scope")
	}
	where := filter + " AND " + monthFilter
	q := `SELECT coalesce((SELECT sum(le.settled_cost_micro_cents) FROM log_entry le WHERE @filter AND le.cost_finalized AND le.result_status IN ('success','error','timeout')),0)
       + coalesce((SELECT sum(lec.cost_micro_cents) FROM log_entry_cost lec WHERE lec.log_entry_id IN
         (SELECT le.id FROM log_entry le WHERE @filter AND le.cost_finalized IS NOT TRUE AND le.result_status IN ('success','error','timeout'))),0)
       + coalesce((SELECT sum(le.settled_cost_micro_cents) FROM log_entry le WHERE @filter AND le.result_status IS NULL AND le.request_id LIKE 'gw-%' AND le.settled_cost_micro_cents>0),0)`
	return strings.ReplaceAll(q, "@filter", where), args, nil
}

func (a *admission) used(ctx context.Context, k budgetKey) (int64, error) {
	v, err := a.snapshots.get(ctx, k, func(ctx context.Context) (budgetValue, error) {
		query, args, err := spendQuery(k)
		if err != nil {
			return budgetValue{}, err
		}
		var value budgetValue
		err = a.db.QueryRowContext(ctx, query, args...).Scan(&value.amount)
		return value, err
	})
	return v.amount.Int64, err
}

type budgetReservation struct {
	month               string
	key, team, provider int
	teamScope           string
}

func (r budgetReservation) note(cache *budgetCache, cost int64) {
	cache.bump(budgetKey{scope: "usage-key", id: r.key, month: r.month}, cost)
	if r.teamScope != "" {
		cache.bump(budgetKey{scope: r.teamScope, id: r.team, provider: r.provider, month: r.month}, cost)
	}
}

// unchecked deals with a limit that could not be checked, for example because Redis or the database is being
// replaced. The request is served: only a limit that is clearly reached rejects it. A caller that is gone already is
// not served, so that its request does not reach the provider.
func unchecked(ctx context.Context, service string, err error) *admissionFailure {
	if ctx.Err() != nil {
		return &admissionFailure{503, service + " unavailable", err}
	}
	log.Printf("%s unavailable, request served: %v", service, err)
	return nil
}

func (a *admission) check(ctx context.Context, k gatewayKey, p admissionPolicy, d deployment, bodyBytes int) (budgetReservation, *admissionFailure) {
	now := time.Now().UTC()
	month := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format(time.RFC3339)
	r := budgetReservation{month: month, key: k.id}
	if p.rpm > 0 || p.tpm > 0 {
		claim, err := a.redis.claim(ctx, k.id, p.rpm, p.tpm, bodyBytes)
		if err == nil && claim == 0 {
			return r, &admissionFailure{429, fmt.Sprintf("RPM limit reached (%d/60s)", p.rpm), nil}
		}
		if err == nil && claim == -1 {
			return r, &admissionFailure{429, fmt.Sprintf("TPM limit reached (%d/60s)", p.tpm), nil}
		}
		if err == nil && claim != 1 {
			err = fmt.Errorf("unexpected reply %d", claim)
		}
		if err != nil {
			if f := unchecked(ctx, "Rate limiter", err); f != nil {
				return r, f
			}
		}
	}
	if f := a.checkProviderCap(ctx, d.provider); f != nil {
		return r, f
	}
	if p.kind != "application" && k.team != 0 {
		cap, err := a.limit(ctx, budgetKey{scope: "limit-provider", id: k.team, provider: d.provider})
		message := "Team monthly budget exceeded for this provider. Contact your admin."
		r.team, r.teamScope, r.provider = k.team, "usage-provider", d.provider
		check := err == nil && cap.amount.Valid
		if err == nil && !cap.present {
			r.teamScope, r.provider = "usage-default", 0
			cap, err = a.limit(ctx, budgetKey{scope: "limit-team", id: k.team})
			check = err == nil && cap.amount.Valid && cap.amount.Int64 > 0
			message = "Team monthly budget exceeded. Contact your admin."
		}
		if check {
			var total int64
			total, err = a.used(ctx, budgetKey{scope: r.teamScope, id: r.team, provider: r.provider, month: month})
			if err == nil && total >= cap.amount.Int64 {
				return r, &admissionFailure{402, message, nil}
			}
		}
		if err != nil {
			if f := unchecked(ctx, "Budget service", err); f != nil {
				return r, f
			}
		}
	}
	if p.kind != "developer" {
		r.teamScope = ""
	}
	cap, err := a.limit(ctx, budgetKey{scope: "limit-key", id: k.id})
	if err == nil && cap.amount.Valid {
		var total int64
		total, err = a.used(ctx, budgetKey{scope: "usage-key", id: k.id, month: month})
		if err == nil && total >= cap.amount.Int64 {
			message := "Personal monthly budget exceeded."
			if p.kind == "application" {
				message = "Application monthly budget exceeded."
			}
			return r, &admissionFailure{402, message, nil}
		}
	}
	if err != nil {
		if f := unchecked(ctx, "Budget service", err); f != nil {
			return r, f
		}
	}
	return r, nil
}

func (a *admission) recordRejection(k gatewayKey, d deployment, f *admissionFailure) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var flag any
	if f.status == 429 {
		flag = false
	}
	_, err := a.db.ExecContext(ctx, `INSERT INTO log_entry(timestamp_request,timestamp_response,api_key_id,team_id,user_id,environment,model_id,provider_id,request_id,result_status,error_message,rate_limit_admitted,cost_finalized,settled_cost_micro_cents,privacy_level,requested_model)
        VALUES(now(),now(),$1,nullif($2,0),nullif($3,0),$4,$5,$6,'gw-'||gen_random_uuid(),'error',$7,$8,true,0,$9::logging_enum,$10::text)`, k.id, k.team, k.user, k.environment, d.model, d.provider, truncateError(fmt.Sprintf("HTTP %d: %s", f.status, f.message)), flag, k.level, d.requestedModel())
	return err
}

type rateStore struct {
	username, password string
	tlsEnabled         bool
	address            string
	idle               chan net.Conn
}

func (s *rateStore) claim(ctx context.Context, key, rpm, tpm, bodyBytes int) (int, error) {
	var conn net.Conn
	fresh := false
	select {
	case conn = <-s.idle:
	default:
		fresh = true
		dial := net.Dialer{Timeout: 3 * time.Second}
		var c net.Conn
		var err error
		if s.tlsEnabled {
			td := tls.Dialer{NetDialer: &dial, Config: &tls.Config{MinVersion: tls.VersionTLS12}}
			c, err = td.DialContext(ctx, "tcp", s.address)
		} else {
			c, err = dial.DialContext(ctx, "tcp", s.address)
		}
		if err != nil {
			return 0, err
		}
		conn = c
	}
	reusable := false
	defer func() {
		if reusable {
			select {
			case s.idle <- conn:
				return
			default:
			}
		}
		conn.Close()
	}()
	deadline := time.Now().Add(3 * time.Second)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return 0, err
	}
	if fresh && s.password != "" {
		auth := []string{"AUTH", s.password}
		if s.username != "" {
			auth = []string{"AUTH", s.username, s.password}
		}
		reply, err := rateCommand(conn, auth)
		if err != nil {
			return 0, err
		}
		if reply != "+OK" {
			return 0, errors.New("rate store authentication failed")
		}
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return 0, err
	}
	tokens := 0
	if bodyBytes > 0 {
		tokens = max(1, bodyBytes/4)
	}
	keyText := strconv.Itoa(key)
	args := []string{"EVALSHA", rateScriptSHA, "3", "gw:rpm:" + keyText, "gw:tpm:" + keyText, "gw:tpm:sum:" + keyText, "60000", strconv.Itoa(max(0, rpm)), strconv.Itoa(max(0, tpm)), strconv.Itoa(tokens), hex.EncodeToString(id[:])}
	reply, err := rateCommand(conn, args)
	if err == nil && strings.HasPrefix(reply, "-NOSCRIPT ") {
		args[0], args[1] = "EVAL", rateScript
		reply, err = rateCommand(conn, args)
	}
	if err != nil {
		return 0, err
	}
	if !strings.HasPrefix(reply, ":") {
		return 0, fmt.Errorf("rate store reply %.100s", reply)
	}
	n, err := strconv.Atoi(reply[1:])
	if err != nil {
		return 0, err
	}
	reusable = true
	return n, nil
}

func rateCommand(conn net.Conn, args []string) (string, error) {
	var req strings.Builder
	fmt.Fprintf(&req, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&req, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(conn, req.String()); err != nil {
		return "", err
	}
	buf, err := bufio.NewReaderSize(conn, 4096).ReadSlice('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(string(buf), "\r\n"), nil
}

const quotaQuery = `SELECT ak.id,ak.key_value,ak.name,ak.key_type::text,ak.team_id,ak.user_id,
 ak.environment,ak.use_custom_permissions,ak.settings::text,ak.default_priority,ak.log::text,
 t.default_cloud_rpm_limit,t.default_cloud_tpm_limit
 FROM api_keys ak LEFT JOIN teams t ON t.id=ak.team_id
 WHERE ak.key_value=$1 AND ak.is_active AND ak.internal_service IS NULL`

// Redis names EVALSHA scripts by their content digest. This is the identifier
// returned by SCRIPT LOAD for rateScript (including its trailing newline).
// The RESP contract test checks that the identifier matches the shipped Lua.
const rateScriptSHA = "da85a47c7c08c10bd455796d2cbfbe134c2b3387"

const rateScript = `local rpm_key = KEYS[1]
local tpm_key = KEYS[2]
local tpm_sum_key = KEYS[3]
-- Shared server time so skewed replica clocks cannot prune each other early.
local redis_time = redis.call('TIME')
local now = tonumber(redis_time[1]) * 1000 + math.floor(tonumber(redis_time[2]) / 1000)
local window_ms = tonumber(ARGV[1])
local rpm_limit = tonumber(ARGV[2])
local tpm_limit = tonumber(ARGV[3])
local tokens = tonumber(ARGV[4])
local member = ARGV[5]
local cutoff = now - window_ms

redis.call('ZREMRANGEBYSCORE', rpm_key, '-inf', cutoff)

-- Drop expired TPM claims and subtract them from the running total
-- so admission does not rescan the whole window on every request.
-- Always subtract — even when TPM is currently disabled — otherwise
-- claims vanish from the set without reducing the sum, and re-enabling
-- TPM yields false 429s (accepted requests can also renew that stale TTL).
local expired = redis.call('ZRANGEBYSCORE', tpm_key, '-inf', cutoff)
local expired_sum = 0
for _, entry in ipairs(expired) do
  local sep = string.find(entry, ':', 1, true)
  if sep then
    expired_sum = expired_sum + tonumber(string.sub(entry, sep + 1))
  end
end
if expired_sum > 0 then
  redis.call('DECRBY', tpm_sum_key, expired_sum)
end
redis.call('ZREMRANGEBYSCORE', tpm_key, '-inf', cutoff)

if rpm_limit > 0 then
  local rpm = redis.call('ZCARD', rpm_key)
  if rpm >= rpm_limit then
    return 0
  end
end

if tpm_limit > 0 then
  local sum = tonumber(redis.call('GET', tpm_sum_key) or '0')
  if sum < 0 then
    sum = 0
    redis.call('SET', tpm_sum_key, '0')
  end
  if sum + tokens > tpm_limit then
    return -1
  end
end

redis.call('ZADD', rpm_key, now, member)
-- Record TPM claims only when also updating the running sum; otherwise
-- enabling TPM mid-window would prune claims that never entered the sum.
if tpm_limit > 0 then
  redis.call('ZADD', tpm_key, now, member .. ':' .. tokens)
  redis.call('INCRBY', tpm_sum_key, tokens)
  redis.call('PEXPIRE', tpm_sum_key, window_ms)
  redis.call('PEXPIRE', tpm_key, window_ms)
end
redis.call('PEXPIRE', rpm_key, window_ms)
return 1
`
