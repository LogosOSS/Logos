package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"logos.local/gateway/credentials"
)

const agentBodyLimit = 32 << 20
const agentIdle = 30 * time.Minute
const agentRelayLockNamespace = 0x4c4f474f

type agentState struct{ activeRemote atomic.Int32 }

var agentCredential = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")
var agentOperatingKey = regexp.MustCompile("^[A-Za-z0-9._~+/=-]{1,512}$")
var agentBeta = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9_,. -]*$")
var agentRetryAfter = regexp.MustCompile("^[0-9]{1,5}$")

type agentIdentity struct {
	session           int64
	workspace         int
	provider, modelID int
	model, target     string
}

// Revalidation checks the same grant and repository policy without returning the provider credential.
func (g *Gateway) lookupAgentGrant(ctx context.Context, hash, tag string, withCredential bool) (agentIdentity, string, bool, error) {
	var grant agentIdentity
	var credential, base string
	var permitted bool
	err := g.db.QueryRowContext(ctx, `SELECT s.id,s.workspace_id,p.id,m.id,m.name,p.base_url,
 CASE WHEN $3 THEN coalesce(nullif(mp.api_key,''),p.api_key,'') ELSE '' END,
 ((s.team_repository_id IS NULL AND s.repo_slug IS NULL AND s.trigger_kind IS DISTINCT FROM 'analysis')
	OR EXISTS (SELECT 1 FROM team_repositories tr JOIN team_privacy_providers pp ON pp.team_id=tr.team_id
	WHERE pp.provider_id=s.inference_provider_id AND tr.id=s.team_repository_id AND lower(tr.repo_slug)=lower(s.repo_slug)
	AND ((s.trigger_kind IS DISTINCT FROM 'analysis' AND tr.agent_enabled)
	    OR (s.trigger_kind='analysis' AND s.no_push AND EXISTS (SELECT 1 FROM ai_workflow_analyses a
	        WHERE a.agent_session_id=s.id AND a.team_repository_id=tr.id AND a.team_id=tr.team_id
	        AND (tr.automatic_workflow_analysis OR NOT (a.automatically_queued OR s.created_by='logos-agent (analysis)')))))) )
	FROM agent_sessions s JOIN models m ON m.id=s.inference_model_id AND m.name=s.model
	JOIN providers p ON p.id=s.inference_provider_id
	JOIN model_provider mp ON mp.model_id=m.id AND mp.provider_id=p.id
	WHERE s.inference_grant_hash=$1 AND s.inference_client_tag=$2
	AND p.base_url=s.inference_base_url AND p.provider_type='cloud' AND p.cloud_provider_type='logos'
	AND ((lower(btrim(coalesce(p.auth_name,'')))='' AND coalesce(p.auth_format,'')='')
	     OR (lower(btrim(coalesce(p.auth_name,''))) IN ('','authorization') AND p.auth_format='Bearer {}'))
	AND s.status IN ('starting','running') AND COALESCE(s.error,'') NOT LIKE 'cancel_requested:%'`, hash, tag, withCredential).Scan(
		&grant.session, &grant.workspace, &grant.provider, &grant.modelID, &grant.model, &base, &credential, &permitted)
	if err == nil {
		grant.target, _ = agentTarget(base)
	}
	return grant, credential, permitted, err
}

func agentTarget(base string) (string, bool) {
	u, e := url.Parse(base)
	if e != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(base, "#%") || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	switch u.EscapedPath() {
	case "", "/", "/v1", "/v1/":
	default:
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if port := u.Port(); port != "" {
		p, e := strconv.Atoi(port)
		if e != nil || p < 1 || p > 65535 {
			return "", false
		}
		if p != 443 {
			host = net.JoinHostPort(host, strconv.Itoa(p))
		} else if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return "https://" + host + "/v1/messages", true
}

func singleAgentHeader(h http.Header, key string) (string, bool) {
	values := h.Values(key)
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	return values[0], true
}

func (g *Gateway) serveAgent(w http.ResponseWriter, r *http.Request) bool {
	mode, unique := singleAgentHeader(r.Header, "X-Logos-Agent-Inference")
	if unique && mode == "" {
		return false
	}
	fail := func() { reject(w, "Invalid agent inference authorization", http.StatusUnauthorized) }
	if !unique || !(r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/")) {
		fail()
		return true
	}
	tag, tok := singleAgentHeader(r.Header, "X-Logos-Client-Tag")
	peer, err := netip.ParseAddr(strings.TrimPrefix(tag, "agent:"))
	secret, sok := singleAgentHeader(r.Header, "X-Logos-Agent-Relay-Secret")
	auth, aok := singleAgentHeader(r.Header, "Authorization")
	expected := os.Getenv("LOGOS_INTERNAL_SECRET")
	if !tok || !sok || !aok || strings.TrimSpace(expected) == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(secret)) != 1 || !strings.HasPrefix(tag, "agent:") || err != nil || peer.Zone() != "" {
		fail()
		return true
	}
	if mode == "local" {
		if !strings.HasPrefix(auth, "Bearer ac1.") || len(auth) > 1031 || len(r.Header.Values("logos_key"))+len(r.Header.Values("logos-key"))+len(r.Header.Values("x-api-key")) != 0 {
			fail()
			return true
		}
		if !g.acquire() {
			reject(w, "Gateway capacity exhausted", 503)
			return true
		}
		defer g.release()
		if r.ContentLength > limit {
			reject(w, "Request body is too large", 413)
			return true
		}
		body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if e != nil {
			reject(w, "Cannot read agent request", 413)
			return true
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		if !g.serveLocalAgentSearch(w, r, body, strings.TrimPrefix(auth, "Bearer "), expected) {
			g.proxyLocal(w, r)
		}
		return true
	}
	token, ok := strings.CutPrefix(auth, "Bearer ")
	if mode != "cloud" || r.Method != "POST" || r.URL.EscapedPath() != "/v1/messages" || !ok || !agentCredential.MatchString(token) {
		fail()
		return true
	}
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		reject(w, "Expected application/json", 415)
		return true
	}
	beta, ok := singleAgentHeader(r.Header, "anthropic-beta")
	if !ok || (len(r.Header.Values("anthropic-beta")) > 0 && (len(beta) > 1024 || !agentBeta.MatchString(beta))) || (r.URL.RawQuery != "" && r.URL.RawQuery != "beta=true") || r.URL.ForceQuery {
		reject(w, "Invalid agent inference request", 400)
		return true
	}
	sum := sha256.Sum256([]byte(token))
	g.agentMessages(w, r, hex.EncodeToString(sum[:]), tag, beta)
	return true
}

// Handle server tools while the relay identity is still available. Each model
// turn goes to the orchestrator with the signed bearer and local-only grants.
func (g *Gateway) serveLocalAgentSearch(w http.ResponseWriter, r *http.Request, body []byte, token, secret string) bool {
	if r.Method != http.MethodPost {
		return false
	}
	var fields object
	switch r.URL.EscapedPath() {
	case "/v1/messages":
		if !mayHaveSearchTool(body) {
			return false
		}
		fields = parseObject(body)
		if !mayHaveSearchTool(fields["tools"]) {
			return false
		}
	case "/v1/web-search":
	default:
		return false
	}
	id, valid := credentials.VerifyAgent(token, secret, time.Now())
	if !valid {
		reject(w, "Invalid agent inference authorization", http.StatusUnauthorized)
		return true
	}
	if denied := g.checkSearchAgent(r.Context(), id); denied != nil {
		reject(w, denied.message, denied.status)
		return true
	}
	if g.serveWebSearch(w, r, body) {
		return true
	}
	// The local model and search may outlive the short-lived relay token.
	// Revalidate the admitted identity before issuing each continuation.
	renew := func(turn *http.Request) *admissionFailure {
		if denied := g.checkSearchAgent(turn.Context(), id); denied != nil {
			return denied
		}
		bearer, err := credentials.IssueAgent(id, secret, time.Now())
		if err != nil {
			return &admissionFailure{http.StatusServiceUnavailable, "Agent credentials unavailable", err}
		}
		turn.Header.Set("Authorization", "Bearer "+bearer)
		return nil
	}
	return g.serveMessageSearch(w, r, gatewayKey{}, admissionPolicy{}, deployment{name: jsonText(fields["model"])}, fields, body, renew)
}

func (g *Gateway) checkSearchAgent(ctx context.Context, id int) *admissionFailure {
	var active bool
	err := g.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM api_keys
        WHERE id=$1 AND is_active AND internal_service='agent')`, id).Scan(&active)
	if err != nil {
		return &admissionFailure{http.StatusServiceUnavailable, "Agent identity database unavailable", err}
	}
	if !active {
		return &admissionFailure{http.StatusUnauthorized, "Invalid agent inference authorization", nil}
	}
	return nil
}

func (g *Gateway) acquireAgentRelay(w http.ResponseWriter) bool {
	if !g.acquire() {
		reject(w, "Gateway capacity exhausted", 503)
		return false
	}
	if g.activeRemote.Add(1) > 8 {
		g.releaseAgentRelay()
		reject(w, "Agent relay is unavailable", 503)
		return false
	}
	return true
}

func (g *Gateway) releaseAgentRelay() {
	g.activeRemote.Add(-1)
	g.release()
}

type agentActivityReader struct {
	io.Reader
	activity *atomic.Int64
	start    time.Time
}

func (r agentActivityReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.activity.Store(int64(time.Since(r.start)))
	}
	return n, err
}

// reserveAgentRelay serializes agent reservations for one source provider and
// checks its current policy in the same transaction that creates the hold.
func (g *Gateway) reserveAgentRelay(ctx context.Context, grant agentIdentity, start time.Time) (int, *admissionFailure) {
	tx, err := g.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, &admissionFailure{503, "Agent relay is unavailable", err}
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1,$2)`, agentRelayLockNamespace, grant.provider); err != nil {
		return 0, &admissionFailure{503, "Agent relay is unavailable", err}
	}
	var limit sql.NullInt64
	var spent int64
	// A missing policy or a cleared limit needs a hold but no monthly ledger scan.
	err = tx.QueryRowContext(ctx, `WITH month AS (
 SELECT date_trunc('month',statement_timestamp() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' AS start
), policy AS (
 SELECT p.limit_micro_cents FROM provider_spend_policies p CROSS JOIN month
 WHERE p.provider_id=$1 AND p.effective_month<=(month.start AT TIME ZONE 'UTC')::date
 ORDER BY p.effective_month DESC LIMIT 1
)
SELECT (SELECT limit_micro_cents FROM policy),
 CASE WHEN (SELECT limit_micro_cents FROM policy) IS NULL THEN 0 ELSE
 (SELECT coalesce(sum(settled_cost_micro_cents),0) FROM log_entry CROSS JOIN month
   WHERE provider_id=$1 AND timestamp_request>=month.start AND timestamp_request<month.start+interval '1 month'
    AND cost_finalized AND settled_cost_micro_cents>0 AND result_status IN ('success','error','timeout'))+
 (SELECT coalesce(sum(lec.cost_micro_cents),0) FROM log_entry le JOIN log_entry_cost lec ON lec.log_entry_id=le.id CROSS JOIN month
   WHERE le.provider_id=$1 AND le.timestamp_request>=month.start AND le.timestamp_request<month.start+interval '1 month'
    AND le.cost_finalized IS NOT TRUE AND le.result_status IN ('success','error','timeout'))+
 (SELECT coalesce(sum(settled_cost_micro_cents),0) FROM log_entry CROSS JOIN month
   WHERE provider_id=$1 AND timestamp_request>=month.start AND timestamp_request<month.start+interval '1 month'
    AND result_status IS NULL AND request_id LIKE 'gw-%' AND settled_cost_micro_cents>0)
 END`, grant.provider).Scan(&limit, &spent)
	if err != nil {
		return 0, &admissionFailure{503, "Agent relay is unavailable", err}
	}
	if limit.Valid && spent >= limit.Int64 {
		return 0, &admissionFailure{402, "Provider monthly spend limit reached", nil}
	}
	forwarded := time.Now()
	if start.IsZero() || start.After(forwarded) {
		start = forwarded
	}
	var id int
	err = tx.QueryRowContext(ctx, `INSERT INTO log_entry
 (timestamp_request,timestamp_forwarding,model_id,provider_id,request_id,cost_finalized,settled_cost_micro_cents,privacy_level,classification_statistics)
 VALUES($1,$2,$3,$4,'gw-agent-'||gen_random_uuid(),true,$5,'BILLING',
  jsonb_build_object('source',jsonb_build_object('kind','agent_relay','session_id',$6::bigint,'workspace_id',$7::integer))) RETURNING id`,
		optionalTime(start), optionalTime(forwarded), grant.modelID, grant.provider, g.admission.config.estimate(), grant.session, grant.workspace).Scan(&id)
	if err != nil {
		return 0, &admissionFailure{503, "Agent relay is unavailable", err}
	}
	if err = tx.Commit(); err != nil {
		return 0, &admissionFailure{503, "Agent relay is unavailable", err}
	}
	return id, nil
}

// A lost response can hide billable work, but DNS, connection, and TLS failures
// before the request was sent must release the source provider's reservation.
func (g *Gateway) dispatchAgent(req *http.Request, c *capture) (*http.Response, error) {
	var sent atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				sent.Store(true)
			}
		},
	}
	client := http.Client{Transport: g.client.Transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	c.chargeUnknown = err == nil || sent.Load()
	return resp, err
}

// relayAgentJSON preserves incremental writes while projecting a bounded copy
// of the complete JSON structure for source-side usage observation.
func (g *Gateway) relayAgentJSON(ctx context.Context, w http.ResponseWriter, body io.Reader, d deployment, c *capture, t *timing) error {
	rd := readUpstream(ctx, body)
	projection := imageProjection{}
	var responseBytes int64
	buf := make([]byte, chunkBytes)
	for {
		n, err := rd.Read(buf)
		if n > 0 {
			responseBytes += int64(n)
			c.outputChars = max(c.outputChars, responseBytes)
			for _, b := range buf[:n] {
				projection.put(b)
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
				return flushErr
			}
		}
		if err != nil {
			if at := rd.latest.Load(); at != nil {
				t.end = *at
			}
			if errors.Is(err, io.EOF) {
				if !projection.overflow && len(projection.data) > 0 {
					g.observe(ctx, d, c, projection.data, t, rd.first)
				}
				if t.first.IsZero() {
					t.first = rd.first
				}
				return nil
			}
			return err
		}
	}
}

func (g *Gateway) agentMessages(w http.ResponseWriter, r *http.Request, hash, tag, beta string) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	_, err := g.db.ExecContext(ctx, `UPDATE agent_sessions s SET inference_client_tag=$2
 WHERE s.inference_grant_hash=$1 AND inference_client_tag IS NULL
 AND s.status IN ('starting','running') AND COALESCE(s.error,'') NOT LIKE 'cancel_requested:%'`, hash, tag)
	if err != nil {
		reject(w, "Agent relay is unavailable", 503)
		return
	}
	grant, key, permitted, err := g.lookupAgentGrant(ctx, hash, tag, true)
	if errors.Is(err, sql.ErrNoRows) {
		reject(w, "Agent inference grant is invalid", 401)
		return
	}
	if err != nil {
		reject(w, "Agent relay is unavailable", 503)
		return
	}
	if !permitted {
		reject(w, "Agent repository privacy does not allow remote inference", 403)
		return
	}
	if grant.target == "" || !agentOperatingKey.MatchString(key) {
		reject(w, "Agent relay is unavailable", 503)
		return
	}
	if !g.acquireAgentRelay(w) {
		return
	}
	defer g.releaseAgentRelay()

	activity := atomic.Int64{}
	start := time.Now()
	go g.watchAgent(ctx, cancel, grant, hash, tag, &activity, start)
	// Revocation also interrupts a client still uploading its request.
	readInterrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(readInterrupted)
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			<-readInterrupted
		}
	}()
	if r.ContentLength > agentBodyLimit {
		reject(w, "Agent inference request is too large", 413)
		return
	}
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, agentBodyLimit))
	if e != nil {
		var size *http.MaxBytesError
		if errors.As(e, &size) {
			reject(w, "Agent inference request is too large", 413)
		} else {
			reject(w, "Invalid agent inference request", 400)
		}
		return
	}
	if !permittedAgentBody(body, grant.model) {
		reject(w, "Invalid agent inference request", 400)
		return
	}
	if f := g.admission.checkProviderCap(ctx, grant.provider); f != nil {
		reject(w, f.message, f.status)
		return
	}
	req, err := http.NewRequestWithContext(ctx, "POST", grant.target, bytes.NewReader(body))
	if err != nil {
		reject(w, "Agent relay is unavailable", 503)
		return
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("anthropic-version", configured("LOGOS_ANTHROPIC_VERSION", "2023-06-01"))
	if beta != "" {
		req.Header.Set("anthropic-beta", beta)
	}
	id, reservationFailure := g.reserveAgentRelay(ctx, grant, start)
	if reservationFailure != nil {
		reject(w, reservationFailure.message, reservationFailure.status)
		return
	}
	d := deployment{model: grant.modelID, provider: grant.provider, dialect: nativeMessages}
	t := timing{}
	c := capture{tokenOperation: true}
	failure := ""
	defer func() {
		if err := g.settle(id, t, c, failure); err != nil {
			log.Printf("settle agent relay %d: %T", id, err)
		}
	}()
	t.call = time.Now()
	resp, err := g.dispatchAgent(req, &c)
	t.end = time.Now()
	if err != nil {
		failure = "remote inference dispatch failed"
		if ctx.Err() != nil {
			reject(w, "Agent inference grant is invalid", 401)
		} else {
			reject(w, "Remote inference is unavailable", 502)
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.chargeUnknown = false
		failure = "remote inference HTTP " + strconv.Itoa(resp.StatusCode)
		agentHTTPError(w, resp)
		return
	}
	ct := resp.Header.Get("Content-Type")
	typ, _, err := mime.ParseMediaType(ct)
	if len(ct) > 128 || err != nil || (typ != "application/json" && typ != "text/event-stream") {
		failure = "invalid remote inference response"
		reject(w, "Invalid remote inference response", 502)
		return
	}
	w.Header().Set("Content-Type", typ)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	// A DB-less observer records usage without rewriting the remote price.
	var observer Gateway
	reader := agentActivityReader{Reader: resp.Body, activity: &activity, start: start}
	if typ == "application/json" {
		err = observer.relayAgentJSON(ctx, w, reader, d, &c, &t)
	} else {
		rd := readUpstream(ctx, reader)
		err = observer.stream(ctx, d, rd, &streamWriter{w: w}, &c, &t)
		if at := rd.latest.Load(); at != nil {
			t.end = *at
		}
		if t.first.IsZero() {
			t.first = rd.first
		}
	}
	if c.providerError != "" {
		failure = c.providerError
	}
	if err != nil {
		failure = "remote inference response interrupted"
		if !c.final {
			c.estimate(body)
		}
		if ctx.Err() == nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	if !c.final {
		c.estimate(body)
	}
}

// Recheck the grant and its current repository scope throughout streaming and pending uploads.
func (g *Gateway) watchAgent(ctx context.Context, cancel context.CancelFunc, grant agentIdentity, hash, tag string, activity *atomic.Int64, start time.Time) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check, done := context.WithTimeout(ctx, 2*time.Second)
			valid, _, permitted, err := g.lookupAgentGrant(check, hash, tag, false)
			done()
			if err != nil || !permitted || valid != grant || time.Since(start)-time.Duration(activity.Load()) >= agentIdle {
				cancel()
				return
			}
		}
	}
}

func agentHTTPError(w http.ResponseWriter, resp *http.Response) {
	code, typ := resp.StatusCode, "api_error"
	switch code {
	case 400, 413, 422:
		typ = "invalid_request_error"
	case 429:
		typ = "rate_limit_error"
		if v := resp.Header.Get("Retry-After"); agentRetryAfter.MatchString(v) {
			w.Header().Set("Retry-After", v)
		}
	case 503, 529:
		typ = "overloaded_error"
	default:
		code = 502
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": typ, "message": "Remote inference request did not succeed"}})
}

// Validate every object before forwarding the exact bytes to the privileged provider.
// Reject duplicate members even when the provider would decode them differently.
func permittedAgentBody(body []byte, model string) bool {
	if !utf8.Valid(body) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	v, e := d.Token()
	if e != nil || v != json.Delim('{') {
		return false
	}
	found := false
	if !agentJSONContainer(d, json.Delim('{'), 1, func(name string, v json.Token) bool {
		if name == "model" {
			s, ok := v.(string)
			found = ok && s == model
			return found
		}
		return true
	}) {
		return false
	}
	_, e = d.Token()
	return found && e == io.EOF
}

func agentJSONContainer(d *json.Decoder, open json.Delim, depth int, member func(string, json.Token) bool) bool {
	if depth > 1000 {
		return false
	}
	var seen map[string]bool
	if open == '{' {
		seen = make(map[string]bool)
	}
	for d.More() {
		var name string
		if open == '{' {
			t, e := d.Token()
			if e != nil {
				return false
			}
			k, ok := t.(string)
			if !ok || seen[k] {
				return false
			}
			seen[k] = true
			name = k
		}
		v, e := d.Token()
		if e != nil {
			return false
		}
		if member != nil && !member(name, v) {
			return false
		}
		if child, ok := v.(json.Delim); ok {
			if (child != '{' && child != '[') || !agentJSONContainer(d, child, depth+1, nil) {
				return false
			}
		}
	}
	v, e := d.Token()
	return e == nil && ((open == '{' && v == json.Delim('}')) || (open == '[' && v == json.Delim(']')))
}
