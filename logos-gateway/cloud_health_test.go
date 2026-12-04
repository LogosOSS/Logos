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
			h.configure([]cloudProvider{{id: 7, name: "cloud-a", origin: "https://provider.test"}})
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
	h.configure([]cloudProvider{{id: 3, name: "cloud-c", origin: "https://c.test"}, {id: 4, name: "cloud-d"}})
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
	h.configure([]cloudProvider{{id: 1, origin: "https://busy.test"}, {id: 2, origin: "https://idle.test"}, {id: 3, origin: "https://new.test"}, {id: 4}})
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
	for _, c := range []struct {
		name       string
		ctx        context.Context
		status     int
		err        error
		recorded   bool
		ok         bool
		class      string
		credential bool
	}{
		{"transport error", live, 0, errors.New("malformed HTTP response"), true, false, "transport", false},
		{"caller cancellation", ended, 0, context.Canceled, false, false, "", false},
		{"401", live, 401, nil, true, false, "http_401", true},
		{"403", live, 403, nil, true, false, "http_403", true},
		{"500", live, 500, nil, true, false, "http_500", false},
		{"503", live, 503, nil, true, false, "http_503", false},
		{"200", live, 200, nil, true, true, "", false},
		{"400", live, 400, nil, true, true, "", false},
		{"404", live, 404, nil, true, true, "", false},
		{"429", live, 429, nil, true, true, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var res *http.Response
			if c.err == nil {
				res = &http.Response{StatusCode: c.status}
			}
			o, recorded := relayOutcome(c.ctx, res, c.err)
			if recorded != c.recorded || o.ok != c.ok || o.class != c.class || o.credential != c.credential {
				t.Fatalf("outcome %+v recorded=%v", o, recorded)
			}
		})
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
	g.cloudHealth.configure([]cloudProvider{{id: 1, name: "cloud-a", origin: probeOrigin(srv.URL + "/v1?api-key=secret")}})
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
	g.cloudHealth.configure([]cloudProvider{{id: 2, name: "cloud-b", origin: origin}})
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
	g.cloudHealth.configure([]cloudProvider{{id: 1, name: "cloud-a", origin: "https://a.test"}, {id: 2, name: "cloud-b", origin: "https://b.test"}})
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
