package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

var (
	realOK      = cloudOutcome{ok: true}
	transportKO = cloudOutcome{class: "transport"}
	serverKO    = cloudOutcome{class: "http_503"}
	authKO      = cloudOutcome{class: "http_401", credential: true}
)

func healthState(h *cloudHealth, id int) (string, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.providers[id]
	if p == nil {
		return "missing", 0
	}
	return p.state(), p.failures
}

func TestCloudHealthStateRule(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	type step struct {
		outcome cloudOutcome
		real    bool
		want    string
	}
	cases := map[string][]step{
		"one failure is not enough": {
			{transportKO, true, "up"},
		},
		"two consecutive real failures mark down, one real success recovers": {
			{transportKO, true, "up"}, {serverKO, true, "down"}, {realOK, true, "up"},
		},
		"a probe success breaks a streak below the threshold": {
			{serverKO, true, "up"}, {realOK, false, "up"}, {transportKO, false, "up"}, {transportKO, false, "down"},
		},
		"a down provider needs two probe successes": {
			{transportKO, false, "up"}, {transportKO, false, "down"}, {realOK, false, "down"}, {realOK, false, "up"},
		},
		"a probe failure between probe successes restarts recovery": {
			{transportKO, true, "up"}, {transportKO, true, "down"}, {realOK, false, "down"}, {transportKO, false, "down"},
			{realOK, false, "down"}, {realOK, false, "up"},
		},
		"probes never clear a credential failure": {
			{authKO, true, "up"}, {authKO, true, "down"}, {realOK, false, "down"}, {realOK, false, "down"},
			{realOK, false, "down"}, {realOK, true, "up"},
		},
		"a credential failure below the threshold survives a probe": {
			{authKO, true, "up"}, {realOK, false, "up"}, {transportKO, false, "down"},
		},
		"probe failures alone mark an idle provider down": {
			{transportKO, false, "up"}, {transportKO, false, "down"},
		},
	}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			var h cloudHealth
			h.configure([]cloudProvider{{id: 7, name: "cloud-a", origins: []string{"https://provider.test"}}})
			if got, _ := healthState(&h, 7); got != "unknown" {
				t.Fatalf("initial state %q, want unknown", got)
			}
			for i, s := range steps {
				h.record(7, "", s.outcome, s.real, now.Add(time.Duration(i)*time.Minute))
				if got, failures := healthState(&h, 7); got != s.want {
					t.Fatalf("step %d (%+v real=%v): state %q (failures %d), want %q", i, s.outcome, s.real, got, failures, s.want)
				}
			}
		})
	}
}

func TestCloudHealthConfigureKeepsHistoryAndDropsRemovedProviders(t *testing.T) {
	var h cloudHealth
	if _, loaded := h.report(); loaded {
		t.Fatal("report claims a provider list before the first load")
	}
	h.record(3, "cloud-c", transportKO, true, time.Now())
	h.record(3, "", transportKO, true, time.Now())
	h.configure([]cloudProvider{{id: 3, name: "cloud-c", origins: []string{"https://c.test"}}, {id: 4, name: "cloud-d"}})
	r, loaded := h.report()
	if !loaded || r.Total != 2 || r.Down != 1 || r.Providers[0].ID != 3 || r.Providers[0].State != "down" || r.Providers[1].State != "unknown" {
		t.Fatalf("report %+v loaded=%v", r, loaded)
	}
	h.configure([]cloudProvider{{id: 4, name: "cloud-d"}})
	if r, _ := h.report(); r.Total != 1 || r.Down != 0 || r.Providers[0].ID != 4 {
		t.Fatalf("removed provider still reported: %+v", r)
	}
}

func TestCloudHealthProbesOnlyIdleProvidersWithAnOrigin(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var h cloudHealth
	h.configure([]cloudProvider{{id: 1, origins: []string{"https://busy.test"}}, {id: 2, origins: []string{"https://idle.test"}}, {id: 3, origins: []string{"https://new.test"}}, {id: 4}})
	h.record(1, "", realOK, true, now.Add(-time.Minute))
	h.record(2, "", realOK, true, now.Add(-cloudHealthIdleAfter))
	var ids []int
	for _, c := range h.idle(now) {
		ids = append(ids, c.id)
	}
	if len(ids) != 2 || ids[0] != 2 || ids[1] != 3 {
		t.Fatalf("idle providers %v, want [2 3]", ids)
	}
}

func TestRelayOutcomeClassification(t *testing.T) {
	live := context.Background()
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	if o, recorded := transportOutcome(live, errors.New("malformed HTTP response")); !recorded || o.ok || o.class != "transport" {
		t.Fatalf("transport error: %+v recorded=%v", o, recorded)
	}
	if _, recorded := transportOutcome(ended, context.Canceled); recorded {
		t.Fatal("caller cancellation was counted")
	}
	for _, c := range []struct {
		status     int
		ok         bool
		class      string
		credential bool
	}{
		{401, false, "http_401", true},
		{403, false, "http_403", true},
		{500, false, "http_500", false},
		{503, false, "http_503", false},
		{200, true, "", false},
		{400, true, "", false},
		{404, true, "", false},
		{429, true, "", false},
	} {
		if o := statusOutcome(c.status); o.ok != c.ok || o.class != c.class || o.credential != c.credential {
			t.Errorf("status %d: %+v", c.status, o)
		}
	}
}

func TestResponseOutcomeFollowsTheRelayedBody(t *testing.T) {
	live := context.Background()
	stopped, stop := context.WithCancelCause(context.Background())
	stop(clientGone)
	drained, finish := context.WithCancelCause(context.Background())
	finish(usageDrained)
	truncated := &upstreamReader{err: io.ErrUnexpectedEOF}
	complete := &upstreamReader{err: io.EOF}
	for _, c := range []struct {
		name     string
		ctx      context.Context
		status   int
		rd       *upstreamReader
		recorded bool
		ok       bool
	}{
		{"complete body", live, 200, complete, true, true},
		{"truncated body", live, 200, truncated, true, false},
		{"failing status during a stop", stopped, 503, complete, true, false},
		{"truncated after the caller left", stopped, 200, truncated, false, false},
		{"incomplete after the caller left", stopped, 200, &upstreamReader{}, false, false},
		{"completed usage drain", drained, 200, complete, true, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o, recorded := responseOutcome(c.ctx, c.status, c.rd)
			if recorded != c.recorded || (recorded && o.ok != c.ok) {
				t.Fatalf("outcome %+v recorded=%v", o, recorded)
			}
		})
	}
}

func TestDeploymentOriginUsesRelayPrecedence(t *testing.T) {
	for _, c := range []struct{ base, endpoint, want string }{
		{"https://base.test/v1", "", "https://base.test"},
		{"https://base.test/v1", "https://endpoint.test/openai/deployments/m/chat/completions?api-version=1", "https://endpoint.test"},
		{"https://base.test", "chat/completions", "https://base.test"},
		{"", "", ""},
	} {
		if got := deploymentOrigin(c.base, c.endpoint); got != c.want {
			t.Errorf("deploymentOrigin(%q, %q) = %q, want %q", c.base, c.endpoint, got, c.want)
		}
	}
	got := groupCloudProviders([]cloudDeploymentRow{
		{1, "cloud-a", "https://base.test", "https://east.test/v1/chat/completions"},
		{1, "cloud-a", "https://base.test", "https://west.test/v1/chat/completions"},
		{1, "cloud-a", "https://base.test", "https://east.test/v1/responses"},
		{2, "cloud-b", "https://b.test/v1", ""},
	})
	if len(got) != 2 || strings.Join(got[0].origins, ",") != "https://east.test,https://west.test" || strings.Join(got[1].origins, ",") != "https://b.test" {
		t.Fatalf("grouped providers %+v", got)
	}
}

func TestTransportErrorClassNeverCarriesErrorText(t *testing.T) {
	err := errors.New(`Post "https://provider.test/v1/chat?api-key=secret": something broke`)
	if got := transportErrorClass(err); got != "transport" {
		t.Fatalf("class %q", got)
	}
	if got := transportErrorClass(context.DeadlineExceeded); got != "timeout" {
		t.Fatalf("deadline class %q", got)
	}
}

func TestProbeOriginDropsPathQueryAndCredentials(t *testing.T) {
	for raw, want := range map[string]string{
		"https://provider.test/openai/v1?api-key=secret": "https://provider.test",
		" https://user:pw@provider.test:8443/v1 ":        "https://provider.test:8443",
		"http://127.0.0.1:9000":                          "http://127.0.0.1:9000",
		"ftp://provider.test":                            "",
		"":                                               "",
		"/relative/path":                                 "",
	} {
		if got := probeOrigin(raw); got != want {
			t.Errorf("probeOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCloudRelayRecordsProviderOutcomes(t *testing.T) {
	g := relayTestGateway(t)
	d := deployment{provider: 9, providerName: "cloud-x", target: "http://synthetic.test/v1/responses"}
	send := func(rt relayRoundTripper) {
		t.Helper()
		g.client.Transport = rt
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		_ = g.cloud(httptest.NewRecorder(), r, gatewayKey{}, d, nil, time.Now(), false)
	}
	fail := func(*http.Request) (*http.Response, error) { return nil, errors.New("malformed HTTP response") }
	answer := func(code int) relayRoundTripper {
		return func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
	}
	send(fail)
	send(fail)
	if state, failures := healthState(&g.cloudHealth, 9); state != "down" || failures != 2 {
		t.Fatalf("after two transport errors: %s/%d", state, failures)
	}
	send(answer(429))
	if state, _ := healthState(&g.cloudHealth, 9); state != "up" {
		t.Fatalf("a provider answer did not recover: %s", state)
	}
	send(answer(503))
	send(answer(401))
	r, _ := g.cloudHealth.report()
	if r.Down != 1 || r.Providers[0].Name != "cloud-x" || r.Providers[0].LastError != "http_401" {
		t.Fatalf("report %+v", r)
	}
}

func TestCloudRelayCountsTruncatedSuccessfulResponses(t *testing.T) {
	g := relayTestGateway(t)
	g.client.Transport = relayRoundTripper(func(*http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(`{"partial":`), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body)}, nil
	})
	d := deployment{provider: 11, providerName: "cloud-t", target: "http://synthetic.test/v1/responses"}
	for range 2 {
		func() {
			defer func() { _ = recover() }()
			_ = g.cloud(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/v1/responses", nil), gatewayKey{}, d, nil, time.Now(), false)
		}()
	}
	r, _ := g.cloudHealth.report()
	if r.Down != 1 || r.Providers[0].LastError != "connection_closed" {
		t.Fatalf("truncated HTTP 200 responses kept the provider up: %+v", r)
	}
}

func TestCloudRelayIgnoresCallerCancellation(t *testing.T) {
	g := relayTestGateway(t)
	started := make(chan struct{})
	g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-r.Context().Done()
		return nil, context.Cause(r.Context())
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	client, cancel := context.WithCancel(req.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = g.cloud(httptest.NewRecorder(), req.WithContext(client), gatewayKey{}, deployment{provider: 5, target: "http://synthetic.test/v1/responses"}, nil, time.Now(), false)
	}()
	<-started
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay did not end after the caller left")
	}
	if state, _ := healthState(&g.cloudHealth, 5); state != "missing" {
		t.Fatalf("caller cancellation was recorded as a provider outcome: %s", state)
	}
}

func tlsGateway(t *testing.T, srv *httptest.Server) *Gateway {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	tr := newTransport()
	tr.TLSClientConfig.RootCAs = pool
	t.Cleanup(tr.CloseIdleConnections)
	return &Gateway{client: http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func TestProbeCountsAnyHTTPAnswerAsWorkingTransport(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Api-Key") != "" {
			t.Errorf("probe sent %s %q with headers %v", r.Method, r.URL, r.Header)
		}
		http.Error(w, "missing credential", http.StatusUnauthorized)
	}))
	srv.EnableHTTP2 = true
	srv.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}}
	srv.StartTLS()
	defer srv.Close()
	g := tlsGateway(t, srv)
	g.cloudHealth.configure([]cloudProvider{{id: 1, name: "cloud-a", origins: []string{probeOrigin(srv.URL + "/v1?api-key=secret")}}})
	g.cloudHealth.record(1, "", transportKO, false, time.Now())
	g.probeIdleCloudProviders(context.Background(), time.Now())
	r, _ := g.cloudHealth.report()
	if p := r.Providers[0]; p.State != "up" || p.ConsecutiveFailures != 0 || p.LastProbeOK == nil || !*p.LastProbeOK {
		t.Fatalf("probe answered with 401 was not counted as a working transport: %+v", p)
	}
}

func TestProbeTransportErrorMarksProviderDown(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	g := tlsGateway(t, srv)
	origin := probeOrigin(srv.URL)
	srv.Close()
	g.cloudHealth.configure([]cloudProvider{{id: 2, name: "cloud-b", origins: []string{origin}}})
	g.probeIdleCloudProviders(context.Background(), time.Now())
	g.probeIdleCloudProviders(context.Background(), time.Now())
	r, _ := g.cloudHealth.report()
	if p := r.Providers[0]; p.State != "down" || p.LastError == "" || p.LastProbeOK == nil || *p.LastProbeOK {
		t.Fatalf("unreachable provider not reported down: %+v", p)
	}
	if r.Down != 1 || r.Total != 1 {
		t.Fatalf("counts %+v", r)
	}
}

func TestCloudHealthEndpoint(t *testing.T) {
	t.Setenv("LOGOS_INTERNAL_SECRET", "health-secret")
	g := &Gateway{}
	get := func(method, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/internal/cloud_health", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	if w := get(http.MethodGet, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status %d", w.Code)
	}
	if w := get(http.MethodGet, "Bearer wrong"); w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong secret status %d", w.Code)
	}
	if w := get(http.MethodPost, "Bearer health-secret"); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", w.Code)
	}
	if w := get(http.MethodGet, "Bearer health-secret"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status before the first load %d", w.Code)
	}
	g.cloudHealth.configure([]cloudProvider{{id: 1, name: "cloud-a", origins: []string{"https://a.test"}}, {id: 2, name: "cloud-b", origins: []string{"https://b.test"}}})
	g.cloudHealth.record(2, "", transportKO, true, time.Now())
	g.cloudHealth.record(2, "", transportKO, true, time.Now())
	w := get(http.MethodGet, "Bearer health-secret")
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status %d, content type %q", w.Code, w.Header().Get("Content-Type"))
	}
	var body struct {
		Providers []map[string]any `json:"providers"`
		Total     int              `json:"providers_total"`
		Down      int              `json:"providers_down"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Total != 2 || body.Down != 1 || body.Providers[1]["state"] != "down" || body.Providers[1]["last_error"] != "transport" {
		t.Fatalf("body %s", w.Body)
	}
	if strings.Contains(w.Body.String(), "a.test") {
		t.Fatalf("report exposes a provider URL: %s", w.Body)
	}
	if w := get(http.MethodHead, "Bearer health-secret"); w.Code != http.StatusOK || w.Body.Len() != 0 {
		t.Fatalf("HEAD status %d body %q", w.Code, w.Body)
	}
}

func TestGatewayHealthStaysALivenessProbe(t *testing.T) {
	g := &Gateway{}
	g.cloudHealth.configure([]cloudProvider{{id: 1}})
	g.cloudHealth.record(1, "", transportKO, true, time.Now())
	g.cloudHealth.record(1, "", transportKO, true, time.Now())
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("liveness status %d", w.Code)
	}
}

func TestProbeServerErrorCannotRecoverADownProvider(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "overloaded", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	g := tlsGateway(t, srv)
	g.cloudHealth.configure([]cloudProvider{{id: 3, name: "cloud-c", origins: []string{probeOrigin(srv.URL)}}})
	g.cloudHealth.record(3, "", serverKO, true, time.Now().Add(-time.Hour))
	g.cloudHealth.record(3, "", serverKO, true, time.Now().Add(-time.Hour))
	for range 3 {
		g.probeIdleCloudProviders(context.Background(), time.Now())
	}
	r, _ := g.cloudHealth.report()
	if p := r.Providers[0]; p.State != "down" || p.LastError != "http_503" || *p.LastProbeOK {
		t.Fatalf("HTTP 503 probes recovered the provider: %+v", p)
	}
}

func TestProbeChecksEveryDeploymentOrigin(t *testing.T) {
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	dead := httptest.NewTLSServer(http.NotFoundHandler())
	g := tlsGateway(t, up)
	deadOrigin := probeOrigin(dead.URL)
	dead.Close()
	g.cloudHealth.configure([]cloudProvider{{id: 4, name: "cloud-d", origins: []string{probeOrigin(up.URL), deadOrigin}}})
	g.probeIdleCloudProviders(context.Background(), time.Now())
	g.probeIdleCloudProviders(context.Background(), time.Now())
	if state, _ := healthState(&g.cloudHealth, 4); state != "down" {
		t.Fatalf("an unreachable deployment origin did not mark the provider down: %s", state)
	}
}
