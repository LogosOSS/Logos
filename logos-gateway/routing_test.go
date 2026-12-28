package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPublicRouteSelection(t *testing.T) {
	for _, op := range []string{"messages", "messages/count_tokens", "rerank", "score", "systemone", "chat/completions", "completions", "responses", "embeddings", "audio/speech", "audio/transcriptions", "audio/translations", "images/generations", "images/edits", "images/variations"} {
		for _, prefix := range []string{"/v1/", "/openai/", "/openai/v1/"} {
			if got := cloudOperation(prefix+op, "POST"); got != op {
				t.Errorf("%s: got %q", prefix+op, got)
			}
			if got := cloudOperation(prefix+op, "GET"); got != "" {
				t.Errorf("GET entered cloud %s", prefix+op)
			}
		}
	}
	for _, path := range []string{"/v1/files", "/v1/messages/other", "/jobs/tasks", "/openai/v2/responses", "/v1/chat/completions/", "/v1/batches"} {
		if cloudOperation(path, "POST") != "" {
			t.Error(path)
		}
	}
	if !listingOrWarmup("/openai/models/the-model/warmup", "POST") || !listingOrWarmup("/v1/models/the-model", "GET") || listingOrWarmup("/v1/models/warmup", "POST") {
		t.Fatal("model listing and warmup")
	}
	for _, path := range []string{"/v2/embed", "/v2/rerank", "/pooling", "/score", "/rerank", "/classify", "/tokenize", "/detokenize"} {
		if !inferencePath(path) || cloudOperation(path, "POST") != path {
			t.Errorf("public inference operation %s", path)
		}
	}
	if !orchestratorModel("LoGoS-v2") || orchestratorModel("ordinary") {
		t.Fatal("automatic model selection")
	}
}

func TestResolvedRecordsTheTypedNameOnlyWhenItIsNotCanonical(t *testing.T) {
	all := []deployment{{model: 1, provider: 1, name: "Synthetic-Large", aliases: []string{"team-default"}}}
	for _, tc := range []struct {
		q, want string
	}{
		{"Synthetic-Large", ""}, {" synthetic-large ", ""}, {"team-default", "team-default"},
		{" TEAM-default ", "TEAM-default"}, {"claude-synthetic-large", "claude-synthetic-large"},
		{"planner-synthetic-large", "planner-synthetic-large"},
	} {
		got := resolved(all, tc.q)
		if len(got) != 1 || got[0].requested != tc.want {
			t.Errorf("resolve %q: %+v", tc.q, got)
			continue
		}
		if value := got[0].requestedModel(); (value == nil) != (tc.want == "") {
			t.Errorf("resolve %q: requested_model %v", tc.q, value)
		}
	}
	if all[0].requested != "" {
		t.Fatal("resolution changed the shared deployment")
	}
}

func TestResolveModelPriorityAndReplicas(t *testing.T) {
	a := deployment{model: 1, provider: 1, name: "A/B:1", kind: "cloud", aliases: []string{"custom", "other"}}
	a2 := a
	a2.provider = 2
	b := deployment{model: 2, provider: 3, name: "other", aliases: []string{"CUSTOM"}}
	all := []deployment{a, a2, b}
	for _, tc := range []struct {
		q   string
		ids []int
	}{
		{" a/B:1 ", []int{1, 2}}, {"OTHER", []int{3}}, {"custom", nil}, {"a_b_1", []int{1, 2}},
		{"planner-A_b_1", []int{1, 2}}, {"Planner-A_b_1-2", []int{1, 2}}, {"planner-A_b_1-1", nil},
		{"planner-A_b_1-999999999999", nil}, {"planner-A_b_1-+2", nil}, {"bad", nil},
	} {
		var ids []int
		for _, d := range resolved(all, tc.q) {
			ids = append(ids, d.provider)
		}
		if !reflect.DeepEqual(ids, tc.ids) {
			t.Errorf("resolve %s: %v", tc.q, ids)
		}
	}
	b.aliases = []string{"A_b_1-2"}
	if len(resolved([]deployment{a, b}, "planner-A_b_1-2")) != 0 {
		t.Fatal("replica collides with existing alias")
	}
	b.privacy = "THIRD_PARTY_HARDWARE"
	a.privacy = "CLOUD_IN_EU_BY_EU_PROVIDER"
	if got, err := chooseNamed([]deployment{a, b}, namedPolicy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER"}, "", "responses"); err != nil || got.model != 1 {
		t.Fatal("privacy")
	}
	for _, d := range []deployment{{kind: "cloud", cloudKind: "anthropic"}, {kind: "cloud", endpoint: "https://cloud.test/anthropic/v1/messages/?version=1"}} {
		if !d.direct() {
			t.Error("cloud delegation", d)
		}
	}
	if (deployment{kind: "logosnode"}).direct() {
		t.Error("worker is not cloud")
	}

}

func TestProviderRequestVariants(t *testing.T) {
	for _, tc := range []struct{ base, endpoint, op, extra, want, rewrite string }{
		{"https://a.test/v1/", "", "embeddings", "", "https://a.test/v1/embeddings", ""},
		{"http://127.0.0.1/base", "relative", "images/generations", "", "http://127.0.0.1/base/v1/images/generations", ""},
		{"https://a.test", "https://other.test/static?keep&b=1&b=2", "audio/speech", "b=3&b=4&x", "https://other.test/static?keep&b=3&b=4&x", ""},
		{"", "https://a.test/openai/deployments/test/chat/completions?api-version=old&t=s", "responses", "", "https://a.test/openai/responses?api-version=2025-04-01-preview&t=s", "test"},
		{"", "https://a.test/openai/deployments/voice/audio/transcriptions?api-version=old", "audio/translations", "api-version=custom", "https://a.test/openai/deployments/voice/audio/translations?api-version=custom", ""},
		{"", "https://a.test/openai/deployments/test/responses?api-version=good", "responses", "", "https://a.test/openai/responses?api-version=good", "test"},
	} {
		t.Setenv("LOGOS_AZURE_RESPONSES_API_VERSION", "2025-04-01-preview")
		d := deployment{base: tc.base, endpoint: tc.endpoint, authName: "X-Service", authFormat: "Tag {}", secret: "fake"}
		if err := d.prepare(tc.op, tc.extra); err != nil || d.target != tc.want || d.azureModel != tc.rewrite || d.headerName != "X-Service" || d.headerValue != "Tag fake" {
			t.Errorf("%s: %s %v", tc.op, d.target, err)
		}
	}
	for _, tc := range []struct {
		base, secret string
		denied       bool
	}{
		{"http://private-network", "credential", true},
		{"http://private-network", "", false},
		{"http://[::1]", "credential", false},
	} {
		d := deployment{base: tc.base, secret: tc.secret}
		if denied := d.prepare("responses", "") != nil; denied != tc.denied {
			t.Errorf("unexpected credential transport decision for %s", tc.base)
		}
	}
	obj := []byte(`{"model":"original","stream":true,"stream_options":{"foo":"unchanged"}}`)
	d := deployment{target: "https://test.invalid/v1/chat/completions"}
	out, err := providerBody(parseObject(obj), obj, d)
	if err != nil || !bytes.Contains(out, []byte(`"include_usage":true`)) || !bytes.Contains(out, []byte(`"foo":"unchanged"`)) {
		t.Fatalf("stream options: %s", out)
	}
	d.target = "https://test.invalid/openai/responses"
	d.azureModel = "deployed"
	out, err = providerBody(parseObject(obj), obj, d)
	if err != nil || !bytes.Contains(out, []byte(`"model":"deployed"`)) || bytes.Contains(out, []byte("include_usage")) {
		t.Fatalf("Azure rewrite: %s", out)
	}
	d = deployment{base: "not a URL"}
	if d.prepare("responses", "") == nil {
		t.Fatal("invalid catalog URL")
	}
}

func TestCORSAndCapacity(t *testing.T) {
	g := &Gateway{cors: parseOrigins("https://app.example"), maxInFlight: 1}
	req := httptest.NewRequest("OPTIONS", "/v1/responses", nil)
	req.Header.Set("Origin", "https://app.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", "Content-Type,logos_key,X-Logos-Workflow-Tag")
	rec := httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Access-Control-Allow-Credentials") != "true" ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "logos_key") ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "X-Logos-Workflow-Tag") {
		t.Fatal(rec.Result())
	}
	req.Header.Set("Origin", "https://elsewhere.example")
	rec = httptest.NewRecorder()
	g.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Error(rec.Code)
	}
	if !g.acquire() {
		t.Fatal("first slot")
	}
	defer g.release()
	r := httptest.NewRecorder()
	g.ServeHTTP(r, httptest.NewRequest("POST", "/v1/responses", nil))
	if r.Code != 503 || g.rejected.Load() != 1 {
		t.Fatal("limit did not reject")
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestOrchestratorWireContract(t *testing.T) {
	proxy, err := orchestratorProxy("http://orchestrator.test")
	if err != nil {
		t.Fatal(err)
	}
	if transport := proxy.Transport.(*http.Transport); transport.Proxy != nil {
		t.Fatal("orchestrator credentials must travel directly to the configured service")
	}
	proxy.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		buf, err := io.ReadAll(r.Body)
		if err != nil || string(buf) != "body" || r.Method != "PATCH" || r.URL.Host != "orchestrator.test" || r.URL.Path != "/jobs/abc" || r.URL.RawQuery != "t=a&t=b" || key(r.Header) != "key" ||
			r.Header.Get("X-Logos-Client-Tag") != "tag" || r.Header.Get("X-Remove") != "" || r.Header.Get("X-Logos-Agent-Token") != "" {
			t.Errorf("unexpected orchestrator request")
			return nil, errors.New("wrong request")
		}
		return &http.Response{StatusCode: 201, Header: http.Header{"X-Result": {"ok"}, "X-Logos-Agent-Relay-Secret": {"internal"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	g := Gateway{local: proxy}
	req := httptest.NewRequest("PATCH", "/jobs/abc?t=a&t=b", strings.NewReader("body"))
	req.Header.Set("Authorization", "Bearer key")
	req.Header.Set("X-Logos-Client-Tag", "tag")
	req.Header.Set("Connection", "X-Remove")
	req.Header.Set("X-Remove", "no")
	req.Header.Set("X-Logos-Agent-Token", "internal")
	rec := httptest.NewRecorder()
	g.proxyLocal(rec, req)
	if rec.Code != 201 || rec.Body.String() != "ok" || rec.Header().Get("X-Result") != "ok" || rec.Header().Get("X-Logos-Agent-Relay-Secret") != "" {
		t.Fatal(rec.Result())
	}
}

// The DB answers key lookup before the server can read a request body.
type authDB struct{ queries int }

func (a *authDB) Connect(context.Context) (driver.Conn, error) { return a, nil }
func (a *authDB) Driver() driver.Driver                        { return a }
func (a *authDB) Open(string) (driver.Conn, error)             { return a, nil }
func (a *authDB) Prepare(string) (driver.Stmt, error)          { return a, nil }
func (a *authDB) Close() error                                 { return nil }
func (a *authDB) Begin() (driver.Tx, error)                    { return nil, errors.New("no transaction") }
func (a *authDB) NumInput() int                                { return 1 }
func (a *authDB) Exec([]driver.Value) (driver.Result, error) {
	return nil, errors.New("unexpected write")
}
func (a *authDB) Query([]driver.Value) (driver.Rows, error) { a.queries++; return emptyAuthRows{}, nil }

type emptyAuthRows struct{}

func (emptyAuthRows) Columns() []string         { return make([]string, 12) }
func (emptyAuthRows) Close() error              { return nil }
func (emptyAuthRows) Next([]driver.Value) error { return io.EOF }

type unreadBody struct{ t *testing.T }

func (b unreadBody) Read([]byte) (int, error) {
	b.t.Error("read before authentication")
	return 0, io.EOF
}
func (b unreadBody) Close() error { return nil }

func TestUnauthenticatedGatewayRejectsBeforeBuffering(t *testing.T) {
	stub := &authDB{}
	db := sql.OpenDB(stub)
	defer db.Close()
	stmt, err := db.Prepare(quotaQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	g := Gateway{admission: &admission{db: db, keyStatement: stmt}}
	for _, path := range []string{"/v1/chat/completions", "/v1/models", "/openai/responses", "/jobs/a"} {
		req := httptest.NewRequest("POST", path, nil)
		req.Header.Set("logos-key", "invalid")
		req.Body = unreadBody{t}
		rec := httptest.NewRecorder()
		g.ServeHTTP(rec, req)
		if rec.Code != 401 {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
	if stub.queries != 4 {
		t.Errorf("unexpected auth query count %d", stub.queries)
	}
}

func TestLocalProxyKeepsSingleGatewayCORSOrigin(t *testing.T) {
	proxy, err := orchestratorProxy("http://orchestrator.test")
	if err != nil {
		t.Fatal(err)
	}
	proxy.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{
			"Access-Control-Allow-Origin": {"*"}, "Vary": {"Accept-Encoding"},
		}, Body: http.NoBody}, nil
	})
	g := Gateway{local: proxy, cors: parseOrigins("https://app.example")}
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("Origin", "https://app.example")
	w := httptest.NewRecorder()
	if g.cors.handle(w, r) {
		t.Fatal("expected cross-origin request to reach orchestrator")
	}
	g.proxyLocal(w, r)
	if origins := w.Result().Header.Values("Access-Control-Allow-Origin"); len(origins) != 1 || origins[0] != "https://app.example" {
		t.Fatalf("unexpected CORS origins: %v", origins)
	}
}

func TestRequestDeadlineBoundsClientIO(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Minute} {
		server := gatewayServer(":0", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			_, deadline := r.Context().Deadline()
			if deadline != (timeout > 0) {
				t.Errorf("context deadline present=%v with timeout %s", deadline, timeout)
			}
		}), timeout)
		if server.ReadTimeout != timeout || server.WriteTimeout != timeout {
			t.Errorf("unexpected read/write deadlines for %s", timeout)
		}
		server.Handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/responses", nil))
	}
}

func TestGatewayTransportKeepsProviderConnectionsWarm(t *testing.T) {
	tr := newTransport()
	if !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() || tr.Protocols.UnencryptedHTTP2() {
		t.Errorf("unexpected upstream protocols %v", tr.Protocols)
	}
	if tr.MaxIdleConnsPerHost != 32 || tr.MaxIdleConns != 100 {
		t.Errorf("unexpected idle connection pool per host %d, total %d", tr.MaxIdleConnsPerHost, tr.MaxIdleConns)
	}
}

func TestDefaultNamedPolicyAllowsEveryProviderLevel(t *testing.T) {
	for _, level := range privacyLevels {
		d := deployment{model: 1, provider: 1, kind: "cloud", privacy: level}
		if !eligibleNamed(d, defaultNamedPolicy, "chat/completions") {
			t.Fatalf("a %s provider must stay selectable; the team scope limits it, not the gateway", level)
		}
	}
}

func TestTeamlessNamedPolicyKeepsTheHistoricalPrivacyCeiling(t *testing.T) {
	policy := namedPolicyForKey(gatewayKey{})
	if policy.privacy != "CLOUD_NOT_IN_EU_BY_US_PROVIDER" {
		t.Fatalf("teamless keys must keep the historical privacy ceiling, got %s", policy.privacy)
	}
	thirdParty := deployment{model: 1, provider: 1, kind: "cloud", privacy: "THIRD_PARTY_HARDWARE"}
	if eligibleNamed(thirdParty, policy, "chat/completions") {
		t.Fatal("teamless keys must not select third-party hardware")
	}
}
