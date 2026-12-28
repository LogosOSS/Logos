package main

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

type priceStub struct {
	reservations, settlements int
	effectiveEffort           string
	calls                     []driver.NamedValue
	err                       error
	reserveErr                error
}

func (s *priceStub) Connect(context.Context) (driver.Conn, error) { return s, nil }
func (s *priceStub) Driver() driver.Driver                        { return s }
func (s *priceStub) Open(string) (driver.Conn, error)             { return s, nil }
func (s *priceStub) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (s *priceStub) Close() error              { return nil }
func (s *priceStub) Begin() (driver.Tx, error) { return nil, errors.New("unexpected transaction") }
func (s *priceStub) QueryContext(_ context.Context, sql string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.HasPrefix(sql, "INSERT INTO log_entry") {
		s.reservations++
		s.effectiveEffort, _ = args[11].Value.(string)
		return &stubResult{value: int64(1)}, s.reserveErr
	}
	if strings.Contains(sql, "SELECT known FROM complete") {
		s.settlements++
		if len(args) > 15 && args[15].Value != "" {
			s.effectiveEffort, _ = args[15].Value.(string)
		}
		return &stubResult{value: true}, nil
	}
	if !strings.Contains(sql, "logos_price_usage") {
		return nil, errors.New("unexpected query")
	}
	s.calls = args
	return &stubResult{value: int64(30000000)}, s.err
}

type stubResult struct {
	value driver.Value
	sent  bool
}

func (f *stubResult) Columns() []string { return []string{"result"} }
func (f *stubResult) Close() error      { return nil }
func (f *stubResult) Next(values []driver.Value) error {
	if f.sent {
		return io.EOF
	}
	f.sent = true
	values[0] = f.value
	return nil
}

func TestNormalize(t *testing.T) {
	raw := map[string]json.RawMessage{}
	err := json.Unmarshal([]byte(`{"input_tokens":10,"output_tokens":4,"total_tokens":14,"cache_read_input_tokens":5,"optional_zero":0,"prompt_tokens_details":{"cached_tokens":4},"output_tokens_details":{"reasoning_tokens":2},"eval_duration":999,"billed_output_text":999,"malformed":-2}`), &raw)
	if err != nil {
		t.Fatal(err)
	}
	want := usage{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14, "prompt_cached_tokens": 5, "completion_reasoning_tokens": 2, "usage_shape_disjoint": 1}
	if got := normalize(raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("counts %v, want %v", got, want)
	}
}

func TestContentAndPriceOnSeparateEvents(t *testing.T) {
	stub := &priceStub{}
	db := sql.OpenDB(stub)
	defer db.Close()
	g := Gateway{db: db}
	state := capture{}
	times := timing{}
	roleAt := time.Unix(1, 0)
	contentAt := roleAt.Add(time.Second)
	observe := func(raw string, at time.Time) string {
		return string(g.observe(context.Background(), deployment{model: 501, provider: 501}, &state, []byte(raw), &times, at))
	}
	observe(`{"choices":[{"delta":{"role":"assistant"}}],"service_tier":"FLEX"}`, roleAt)
	if !times.first.IsZero() {
		t.Fatal("role delta set first token")
	}
	observe(`{"choices":[{"delta":{"content":"hi"}}]}`, contentAt)
	got := observe(`{"usage":{"prompt_tokens":17,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":12},"total_tokens":20}}`, contentAt.Add(time.Second))
	if !times.first.Equal(contentAt) || state.outputChars != 2 {
		t.Fatalf("unexpected token timing or content length: %v, %d", times.first, state.outputChars)
	}
	if gotTier := stub.calls[3].Value; gotTier != "flex" {
		t.Fatalf("queried tier %v", gotTier)
	}
	if state.counts["prompt_cached_tokens"] != 12 || !strings.Contains(got, `"cost":0.3`) || !strings.Contains(got, `"cost_currency":"USD"`) || !strings.Contains(got, `"prompt_tokens_details":{"cached_tokens":12}`) {
		t.Fatalf("counts %v and JSON %s", state.counts, got)
	}
}

func TestPriceUnavailablePreservesBytesAndUsage(t *testing.T) {
	db := sql.OpenDB(&priceStub{err: errors.New("unavailable")})
	defer db.Close()
	g := Gateway{db: db}
	state := capture{}
	raw := []byte(`{"usage": {"prompt_tokens": 4}}`)
	out := g.observe(context.Background(), deployment{}, &state, raw, &timing{}, time.Now())
	if !bytes.Equal(out, raw) || state.counts["prompt_tokens"] != 4 {
		t.Fatalf("got %s / %v", out, state.counts)
	}
}

func TestStreamingPreservesUnpricedLinesAndCompletes(t *testing.T) {
	large := "data: " + strings.Repeat("z", 260<<10) + "\n\n"
	raw := ": keep-alive\r\n\r\n" + large + "data:{\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\r\n\r\nevent: error\ndata: {\"error\":{\"message\":\"busy\"}}\n\ndata:[DONE]\n\n"
	state := capture{}
	times := timing{}
	rr := httptest.NewRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	src := readUpstream(ctx, strings.NewReader(raw))
	err := (&Gateway{}).stream(ctx, deployment{}, src, &streamWriter{w: rr}, &state, &times)
	if err != nil {
		t.Fatal(err)
	}
	if !rr.Flushed || !state.terminal || state.providerError != "busy" || times.first.IsZero() {
		t.Fatalf("stream did not flush, finish or report error/timing: %v, %+v, %+v", rr.Flushed, state, times)
	}
	if !bytes.Equal(rr.Body.Bytes(), []byte(raw)) {
		t.Fatal("changed unpriced stream")
	}
}

func TestConnectionHeaders(t *testing.T) {
	in := http.Header{"Connection": []string{"X-Remove, Upgrade"}, "X-Remove": []string{"must not pass"}, "Content-Length": []string{"100"}, "X-Origin": []string{"foo", "bar"}}
	out := http.Header{}
	copyHeaders(out, in)
	if !reflect.DeepEqual(out, http.Header{"X-Origin": []string{"foo", "bar"}}) {
		t.Fatalf("header set %v", out)
	}
}

func TestNativeProviderUsageAndDisconnectEstimate(t *testing.T) {
	raw := jsonObject{}
	if err := json.Unmarshal([]byte(`{"candidatesTokenCount":3,"thoughtsTokenCount":4,"cachedContentTokenCount":2,"cacheReadInputTokens":1,"input_tokens_details":{"image_tokens":6},"completion_tokens_details":{"audio_tokens":8},"too_large_for_storage":4294967296,"eval_count":20,"billed_input_uncached":50}`), &raw); err != nil {
		t.Fatal(err)
	}
	want := usage{"completion_tokens": 7, "completion_reasoning_tokens": 4, "prompt_cached_tokens": 2, "usage_shape_disjoint": 1, "prompt_image_tokens": 6, "completion_audio_tokens": 8, "too_large_for_storage": 4294967296}
	if got := normalize(raw); !reflect.DeepEqual(got, want) {
		t.Errorf("canonical counts %v, want %v", got, want)
	}
	state := capture{}
	times := timing{}
	at := time.Unix(2, 0)
	g := new(Gateway)
	g.observe(t.Context(), deployment{}, &state, []byte(`{"type":"message_start","usage":{"output_tokens":1}}`), &times, at)
	if state.final || !times.first.IsZero() {
		t.Fatalf("message start finalized the response: %+v, %+v", state, times)
	}
	g.observe(t.Context(), deployment{}, &state, []byte(`{"type":"content_block_delta","delta":{"thinking":"🚀🌱","partial_json":"abc"}}`), &times, at)
	g.observe(t.Context(), deployment{}, &state, []byte(`{"choices":[{"delta":{"content":[{"text":"🌳"},{"other":"ignored"},"ö"],"tool_calls":[{"function":{"arguments":"ab"}}]}}]}`), &times, at)
	state.estimate([]byte("abc🚀"))
	if got, want := state.counts, (usage{"prompt_tokens": 2, "completion_tokens": 3, "total_tokens": 5, "usage_estimated": 1}); !reflect.DeepEqual(got, want) || !times.first.Equal(at) {
		t.Errorf("estimated %v, want %v; timing %+v", got, want, times)
	}
	zero := capture{}
	g.observe(t.Context(), deployment{}, &zero, []byte(`{"usage":{"input_tokens":0,"output_tokens":0}}`), &timing{}, at)
	zero.estimate([]byte("prompt"))
	if !zero.nothing || len(zero.counts) > 0 {
		t.Fatalf("final zero usage estimated: %+v", zero)
	}
}

func TestLimitedResponseCaptureAndBillingPrivacy(t *testing.T) {
	g := new(Gateway)
	jsonBody := []byte(`{"usage":{"input_tokens":2},"value":"secret"}`)
	largeJSON := []byte(`{"value":"` + strings.Repeat("x", jsonCaptureLimit) + `","usage":{"input_tokens":2}}`)
	for _, tc := range []struct {
		name        string
		body        []byte
		retain      bool
		opaque      bool
		wantCapture bool
		wantUsage   bool
	}{
		{"billing", jsonBody, false, false, false, true},
		{"full", jsonBody, true, false, true, true},
		{"large", largeJSON, true, false, false, true},
		{"wrong-content-type", jsonBody, true, true, true, true},
		{"binary", []byte{0, 2, 254, 1}, false, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c := capture{}
			times := timing{}
			rd := readUpstream(t.Context(), bytes.NewReader(tc.body))
			var err error
			if tc.opaque {
				err = g.relayOpaque(t.Context(), w, deployment{}, rd, &c, &times, tc.retain)
			} else {
				err = g.relayJSON(t.Context(), w, deployment{}, rd, &c, &times, tc.retain)
			}
			if err != nil || !bytes.Equal(w.Body.Bytes(), tc.body) {
				t.Fatalf("response size=%d, transfer error %v", w.Body.Len(), err)
			}
			if tc.wantCapture != (c.responseBody != nil) || (c.responseBody != nil && !bytes.Equal(c.responseBody, tc.body)) {
				t.Errorf("capture size %d", len(c.responseBody))
			}
			if tc.wantUsage != (c.counts["prompt_tokens"] == 2) {
				t.Errorf("usage %v", c.counts)
			}
		})
	}
}

func TestLargeJSONReportedUsage(t *testing.T) {
	padding := strings.Repeat("x", jsonCaptureLimit)
	embedding := strings.Repeat("0,", jsonCaptureLimit/2) + "0"
	stub := new(priceStub)
	db := sql.OpenDB(stub)
	defer db.Close()
	g := &Gateway{db: db}
	for _, tc := range []struct {
		name    string
		body    []byte
		counts  usage
		nothing bool
	}{
		{"embedding input only", []byte(`{"data":[{"embedding":[` + embedding + `]}],"\u0075sage":{"input_tokens":7}}`), usage{"prompt_tokens": 7}, false},
		{"nested response usage", []byte(`{"response":{"padding":"` + padding + `","usageMetadata":{"promptTokenCount":11,"candidatesTokenCount":5}}}`), usage{"prompt_tokens": 11, "completion_tokens": 5}, false},
		{"measured zero", []byte(`{"usage":{"total_tokens":0},"padding":"` + padding + `"}`), usage{}, true},
		{"unmetered embedding", []byte(`{"data":[{"embedding":[` + embedding + `]}]}`), usage{}, false},
		{"unrelated nested usage", []byte(`{"data":[{"usage":{"input_tokens":5}}],"padding":"` + padding + `"}`), usage{}, false},
		{"truncated response", []byte(`{"usage":{"total_tokens":5},"padding":"` + padding + `"`), usage{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c := capture{tokenOperation: true}
			rd := readUpstream(t.Context(), bytes.NewReader(tc.body))
			if err := g.relayJSON(t.Context(), w, deployment{}, rd, &c, &timing{}, true); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(w.Body.Bytes(), tc.body) || c.responseBody != nil {
				t.Fatalf("wire body changed or private body retained: wire=%d capture=%d", w.Body.Len(), len(c.responseBody))
			}
			if !reflect.DeepEqual(ledgerCounts(c), tc.counts) || c.nothing != tc.nothing {
				t.Fatalf("usage %v, measured zero %v", c.counts, c.nothing)
			}
			if len(stub.calls) != 0 {
				t.Fatal("passthrough response triggered an extra price lookup")
			}
		})
	}
}

func TestBillingProjectionAcrossChunks(t *testing.T) {
	input := []byte(` {
		"service_tier" : "flex", "duration": 12.5,
		"response":{"output":[{"text":"ignore \"usage\""}],
		"usage":{"input_tokens":8,"input_tokens_details":{"cached_tokens":3}}}
	} `)
	for _, size := range []int{1, 17, len(input)} {
		var projection billingJSONProjection
		for i := 0; i < len(input); i += size {
			_, _ = projection.Write(input[i:min(i+size, len(input))])
		}
		root := objectOf(projection.projected())
		response := objectOf(root["response"])
		counts := normalize(objectOf(response["usage"]))
		if len(root) != 3 || textOf(root["service_tier"]) != "flex" || string(root["duration"]) != "12.5" ||
			len(response) != 1 || counts["prompt_tokens"] != 8 || counts["prompt_cached_tokens"] != 3 {
			t.Fatalf("chunk size %d: unexpected projection %s", size, projection.projected())
		}
	}
}

func TestBillingProjectionBounds(t *testing.T) {
	var projection billingJSONProjection
	longKey := strings.Repeat("x", projectedJSONKeyLimit+1)
	longError := strings.Repeat("x", projectionFieldLimit("error")+1)
	_, _ = fmt.Fprintf(&projection, `{%q:1,"error":%q,"usage":{"input_tokens":9}}`, longKey, longError)
	root := objectOf(projection.projected())
	if len(root) != 1 || string(root["usage"]) != `{"input_tokens":9}` {
		t.Fatal("oversized metadata must not prevent capture of later usage")
	}
	for _, raw := range []string{`[{"usage":{"input_tokens":9}}]`, `{"usage":{"input_tokens":9}}{}`, `{"usage":null]`} {
		var invalid billingJSONProjection
		_, _ = io.WriteString(&invalid, raw)
		if invalid.projected() != nil {
			t.Fatalf("accepted invalid billing envelope %s", raw)
		}
	}
}

func TestPrivateResponseHeaders(t *testing.T) {
	in := http.Header{
		"connection": {"secret-hop"}, "Secret-Hop": {"internal"}, "X-Logos-Agent-Inference": {"forbidden"},
		"X-Logos-Agent-Token": {"secret"}, "X-Logos-Agent-Relay-Secret": {"secret"}, "Proxy-Connection": {"keep-alive"},
		"Content-Length": {"123"}, "Access-Control-Allow-Origin": {"*"}, "Vary": {"Accept-Encoding"}, "X-Provider": {"public"}}
	out := http.Header{"Access-Control-Allow-Origin": {"https://client.example"}, "Vary": {"Origin"}}
	copyHeaders(out, in)
	want := http.Header{"Access-Control-Allow-Origin": {"https://client.example"}, "Vary": {"Origin", "Accept-Encoding"}, "X-Provider": {"public"}}
	if !reflect.DeepEqual(out, want) {
		t.Errorf("got %v, want %v", out, want)
	}
}

type relayRoundTripper func(*http.Request) (*http.Response, error)

func (fn relayRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// The provider returns a response header, then stays silent until canceled.
func TestSilentProviderDrainReleasesOwner(t *testing.T) {
	started := make(chan struct{})
	g := relayTestGateway(t)
	g.drainTimeout = 20 * time.Millisecond
	g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
		pr, pw := io.Pipe()
		go func() { <-r.Context().Done(); _ = pw.CloseWithError(context.Cause(r.Context())) }()
		close(started)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: pr}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	client, cancel := context.WithCancel(req.Context())
	req = req.WithContext(client)
	result := make(chan error, 1)
	go func() {
		result <- g.cloud(httptest.NewRecorder(), req, gatewayKey{input: []byte("abcd")}, deployment{target: "http://synthetic.test/v1/responses"}, nil, time.Now(), true)
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("silent provider outlived drain")
	}
	if g.occupancy.active != 0 {
		t.Errorf("leaked relay ownership: %d", g.occupancy.active)
	}
}

func relayTestGateway(t *testing.T) *Gateway {
	t.Helper()
	db := sql.OpenDB(&priceStub{})
	t.Cleanup(func() { db.Close() })
	return &Gateway{db: db, admission: &admission{}}
}

func TestNDJSONFlushesFirstRecordBeforeEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const media = "application/x-ndjson"
		const first = "{\"token\":1}\n"
		const last = "{\"done\":true}\n"
		g := relayTestGateway(t)
		reader, writer := io.Pipe()
		defer writer.Close()
		g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
			r.Body.Close()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {media}}, Body: reader}, nil
		})
		w := httptest.NewRecorder()
		body := []byte("{\"stream\":true}")
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		done := make(chan error, 1)
		go func() {
			d := deployment{target: "http://synthetic.test/v1/chat/completions"}
			done <- g.cloud(w, req, gatewayKey{}, d, body, time.Now(), true)
		}()

		if _, err := io.WriteString(writer, first); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if !w.Flushed || w.Body.String() != first || w.Header().Get("Content-Type") != media {
			t.Fatalf("first record: flushed=%v type=%q body=%q", w.Flushed, w.Header().Get("Content-Type"), w.Body.String())
		}
		if _, err := io.WriteString(writer, last); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if w.Code != http.StatusOK || w.Body.String() != first+last {
			t.Fatalf("status %d, body %q", w.Code, w.Body.String())
		}
	})
}

func TestProviderHeadersAndMethod(t *testing.T) {
	g := relayTestGateway(t)
	g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPut || r.Header.Get("Authorization") != "Bearer provider" || r.Header.Get("X-Image-Deployment") != "image" || r.Header.Get("logos-key") != "" || r.Header.Get("Cookie") != "" {
			t.Fatalf("upstream headers %v method %s", r.Header, r.Method)
		}
		return &http.Response{StatusCode: 201, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
	})
	d := deployment{target: "http://synthetic.test/request", headerName: "Authorization", headerValue: "Bearer provider", extraHeaders: http.Header{"X-Image-Deployment": {"image"}}}
	r := httptest.NewRequest(http.MethodPut, "/v1/responses", nil)
	r.Header.Set("logos-key", "secret")
	r.Header.Set("Cookie", "private")
	w := httptest.NewRecorder()
	if err := g.cloud(w, r, gatewayKey{}, d, nil, time.Now(), false); err != nil || w.Code != 201 || w.Body.String() != `{"ok":true}` {
		t.Fatalf("status=%d err=%v, body=%s", w.Code, err, w.Body)
	}
}

func TestClientDisconnectBeforeProviderResponse(t *testing.T) {
	g := relayTestGateway(t)
	started := make(chan struct{}, 1)
	g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
		started <- struct{}{}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	clientCtx, cancelClient := context.WithCancel(req.Context())
	req = req.WithContext(clientCtx)
	w := httptest.NewRecorder()
	result := make(chan error, 1)
	go func() {
		result <- g.cloud(w, req, gatewayKey{}, deployment{provider: 1, providerName: "synthetic", target: "http://synthetic.test/v1/responses"}, nil, time.Now(), false)
	}()
	<-started
	cancelClient()
	var err error
	select {
	case err = <-result:
	case <-time.After(2 * time.Second):
		t.Fatal("relay outlived the client disconnect")
	}
	var logged relayLogged
	if !errors.As(err, &logged) {
		t.Fatalf("expected the diagnosed failure marker, got %v", err)
	}
	if logged.Error() != "relay failure logged" {
		t.Errorf("marker message exposes the endpoint: %q", logged.Error())
	}
	if !errors.Is(errors.Unwrap(err), context.Canceled) {
		t.Errorf("marker lost the cancellation chain: %v", err)
	}
	if !strings.Contains(w.Body.String(), "client disconnected before provider response") {
		t.Errorf("recorded failure %q", w.Body.String())
	}
	if report, _ := g.cloudHealth.report(); len(report.Providers) != 0 {
		t.Errorf("client disconnect counted against the provider: %+v", report.Providers)
	}
}

func TestProviderTransportFailureRecordsHealth(t *testing.T) {
	g := relayTestGateway(t)
	g.client.Transport = relayRoundTripper(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("dial synthetic.test: %w", syscall.ECONNREFUSED)
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	err := g.cloud(w, r, gatewayKey{}, deployment{provider: 1, providerName: "synthetic", target: "http://synthetic.test/v1/chat/completions"}, nil, time.Now(), false)
	var logged relayLogged
	if !errors.As(err, &logged) {
		t.Fatalf("expected the diagnosed failure marker, got %v", err)
	}
	if logged.Error() != "relay failure logged" {
		t.Errorf("marker message exposes the endpoint: %q", logged.Error())
	}
	if !errors.Is(errors.Unwrap(err), syscall.ECONNREFUSED) {
		t.Errorf("marker lost the transport chain: %v", err)
	}
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "upstream unavailable") {
		t.Errorf("status %d body %q", w.Code, w.Body)
	}
	report, _ := g.cloudHealth.report()
	if len(report.Providers) != 1 || report.Providers[0].ConsecutiveFailures != 1 || report.Providers[0].LastError != "connection_refused" {
		t.Errorf("provider health not recorded: %+v", report.Providers)
	}
}

func TestForwardNamedLogsProviderFailureOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		stub      *priceStub
		transport relayRoundTripper
		wantBody  string
		wantLog   string
	}{
		{"pre-response transport failure", &priceStub{}, relayRoundTripper(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("dial synthetic.test: %w", syscall.ECONNREFUSED)
		}), "upstream unavailable", "connection_refused"},
		{"reserve failure", &priceStub{reserveErr: errors.New("reservation store unavailable")}, nil, "reservation failed", "cloud forward failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sql.OpenDB(tc.stub)
			t.Cleanup(func() { db.Close() })
			g := &Gateway{db: db, admission: newAdmission(db, "")}
			if tc.transport != nil {
				g.client.Transport = tc.transport
			}
			g.admission.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Minute)})
			g.admission.snapshots.entries[budgetKey{scope: "limit-key", id: 7}] = &budgetEntry{value: budgetValue{}, loaded: time.Now()}
			body := []byte(`{"model":"synthetic-model","messages":[{"role":"user","content":"hi"}]}`)
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
			w := httptest.NewRecorder()
			var logs bytes.Buffer
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			g.forwardNamed(w, r, gatewayKey{id: 7}, admissionPolicy{kind: "application"}, deployment{provider: 5, base: "http://synthetic.test/v1/"}, parseObject(body), body, time.Now(), "chat/completions")
			if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), tc.wantBody) {
				t.Fatalf("status %d body %q", w.Code, w.Body)
			}
			if n := strings.Count(logs.String(), "cloud forward failed"); n != 1 || !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("failure logged %d times, want once containing %q: %s", n, tc.wantLog, logs.String())
			}
		})
	}
}

func TestIncompleteProviderBodyAbortsCommittedResponse(t *testing.T) {
	g := relayTestGateway(t)
	g.client.Transport = relayRoundTripper(func(*http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(io.ErrUnexpectedEOF))
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(body)}, nil
	})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", nil)
	defer func() {
		if recovered := recover(); recovered != http.ErrAbortHandler {
			t.Errorf("expected transport abort, got %v", recovered)
		}
		if w.Code != 200 || w.Body.String() != "partial" || g.occupancy.active != 0 {
			t.Errorf("status %d, body %q, active relays %d", w.Code, w.Body.String(), g.occupancy.active)
		}
	}()
	_ = g.cloud(w, r, gatewayKey{}, deployment{target: "http://synthetic.test/v1/audio/speech"}, nil, time.Now(), false)
}

func TestNestedMultipartDeltaCountsOnlyVisibleText(t *testing.T) {
	raw := json.RawMessage(`[ "a", [{"text":["ö",{"text":"🌱"}]}], {"other":"ignored"}, {"text":{"text":"ignored"}}, 2e400 ]`)
	if n := textLength(raw); n != 3 {
		t.Errorf("output has %d characters, want 3", n)
	}
}

func TestAudioDurationUsage(t *testing.T) {
	for _, tc := range []struct {
		body  string
		audio bool
		want  int64
		ok    bool
	}{
		{`{"duration":"3.3596875"}`, true, 3360, true},
		{`{"duration":4,"usage":{"type":"duration","seconds":1.0001}}`, true, 1001, true},
		{`{"usage":{"seconds":2}}`, true, 2000, true},
		{`{"usage":{"seconds":0}}`, true, 0, true},
		{`{"duration":"NaN"}`, true, 0, false}, {`{"duration":-1}`, true, 0, false},
		{`{"duration":1e16}`, true, 0, false}, {`{"duration":false}`, true, 0, false},
		{`{"duration":4,"usage":{"input_tokens":10}}`, true, 0, false},
		{`{"duration":3}`, false, 0, false},
	} {
		c := capture{audioDuration: tc.audio}
		g := Gateway{}
		g.observe(t.Context(), deployment{}, &c, []byte(tc.body), &timing{}, time.Now())
		n, ok := c.counts["audio_milliseconds"]
		if ok != tc.ok || n != tc.want {
			t.Errorf("%s (audio=%v): usage %v", tc.body, tc.audio, c.counts)
		}
		if _, ok := c.counts["seconds"]; ok {
			t.Errorf("duplicate duration quantity: %v", c.counts)
		}
	}
}
