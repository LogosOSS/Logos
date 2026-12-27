package main

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"logos.local/gateway/credentials"
)

const unsupportedEffort = `{"error":{"message":"Unsupported reasoning effort. Supported values are high, low"}}`

func TestSelectedModelEffortRetry(t *testing.T) {
	const secret = "synthetic"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			kind          string
			calls, status int
			effort        string
		}{
			{"retry", 2, 200, "high"},
			{"again", 2, 400, "high"},
			{"blocked", 1, 402, "xhigh"},
			{"expired", 1, 503, "xhigh"},
			{"other error", 1, 400, "xhigh"},
			{"named", 1, 400, "xhigh"},
			{"invalid tag", 1, 400, "xhigh"},
			{"unchanged", 1, 400, "high"},
			{"usage", 1, 400, "xhigh"},
			{"oversize", 1, 400, "xhigh"},
			{"event", 1, 400, "xhigh"},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.kind, stream), func(t *testing.T) {
				stub := &priceStub{}
				db := sql.OpenDB(stub)
				defer db.Close()
				g := Gateway{db: db, admission: &admission{}}
				lease := func(blocked bool) {
					g.admission.caps.blocked.Store(&providerLease{time.Now().Add(time.Minute), map[int]bool{7: blocked}})
				}
				lease(false)
				k := gatewayKey{id: 2, reasoningEffort: "xhigh"}
				if tc.kind == "unchanged" {
					k.reasoningEffort = "high"
				}
				d := deployment{name: "synthetic", provider: 7, target: "http://synthetic.test/v1/chat/completions"}
				body := []byte(fmt.Sprintf(`{"reasoning_effort":%q,"seed":9007199254740993,"stream":%t}`, k.reasoningEffort, stream))
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				switch tc.kind {
				case "named":
				case "invalid tag":
					req.Header.Set(credentials.SelectionHeader, credentials.SelectionTag(3, d.name, secret))
				default:
					req.Header.Set(credentials.SelectionHeader, credentials.SelectionTag(k.id, d.name, secret))
				}
				calls := 0
				var first string
				g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
					calls++
					sent, err := io.ReadAll(r.Body)
					r.Body.Close()
					want := k.reasoningEffort
					if calls == 2 {
						want = "high"
					}
					if err != nil || r.Header.Get(credentials.SelectionHeader) != "" || reasoningEffort(parseObject(sent)) != want || !strings.Contains(string(sent), "9007199254740993") || int64(len(sent)) != r.ContentLength {
						t.Fatalf("attempt %d body %q, err %v", calls, sent, err)
					}
					status, media, answer := 400, "application/json", unsupportedEffort
					if calls == 1 {
						switch tc.kind {
						case "blocked":
							lease(true)
						case "expired":
							g.admission.caps.blocked.Store(nil)
						case "other error":
							answer = `{"error":{"message":"bad format"}}`
						case "usage":
							answer = `{"usage":{"total_tokens":3},"message":"effort supported values: high"}`
						case "oversize":
							answer = strings.Repeat(" ", 1<<20+1) + answer
						case "event":
							media = "text/event-stream"
							answer = "data: " + answer + "\n\n"
						}
						first = answer
					} else if tc.kind != "again" {
						status = 200
						answer = `{"choices":[{"message":{"content":"hello"}}],"usage":{"total_tokens":3}}`
						if stream {
							media = "text/event-stream"
							answer = "data: " + answer + "\n\ndata: [DONE]\n\n"
						}
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
				})
				w := httptest.NewRecorder()
				_ = g.cloud(w, req, k, d, body, time.Now(), stream)
				if calls != tc.calls || w.Code != tc.status {
					t.Fatalf("got %d calls and HTTP %d, want %d and %d", calls, w.Code, tc.calls, tc.status)
				}
				if tc.status == 200 && (!strings.Contains(w.Body.String(), "hello") || strings.Contains(w.Body.String(), "Unsupported") || strings.Contains(w.Body.String(), "[DONE]") != stream) {
					t.Fatalf("bad success %q", w.Body)
				}
				if tc.kind == "usage" {
					// The relay adds price metadata to metered responses, including errors.
					fields := parseObject(w.Body.Bytes())
					usage := parseObject(fields["usage"])
					if jsonText(fields["message"]) != "effort supported values: high" || string(usage["total_tokens"]) != "3" || string(usage["cost"]) != "0.3" {
						t.Fatalf("lost measured usage: %s", w.Body)
					}
				} else if tc.status == 400 && w.Body.String() != first {
					t.Errorf("original provider error changed, got %d bytes", w.Body.Len())
				}
				if stub.reservations != 1 || stub.settlements != 1 || stub.effectiveEffort != tc.effort {
					t.Fatalf("ledger %d/%d, effort %q", stub.reservations, stub.settlements, stub.effectiveEffort)
				}
			})
		}
	}
}
func TestSelectedResponsesEffort(t *testing.T) {
	const secret = "synthetic"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			g := relayTestGateway(t)
			g.admission.caps.blocked.Store(&providerLease{time.Now().Add(time.Minute), map[int]bool{}})
			d := deployment{name: "example", provider: 3, target: "http://synthetic.test/v1/responses"}
			k := gatewayKey{id: 2, reasoningEffort: "xhigh"}
			original := fmt.Sprintf(`{"input":"hi","reasoning":{"effort":"xhigh","summary":"auto"},"stream":%t}`, stream)
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			req.Header.Set(credentials.SelectionHeader, credentials.SelectionTag(k.id, d.name, secret))
			var sent []string
			g.client.Transport = relayRoundTripper(func(r *http.Request) (*http.Response, error) {
				data, err := io.ReadAll(r.Body)
				r.Body.Close()
				fields := parseObject(data)
				if err != nil || jsonText(parseObject(fields["reasoning"])["summary"]) != "auto" {
					t.Fatal("lost sibling field", err)
				}
				sent = append(sent, reasoningEffort(fields))
				status, media, answer := 400, "application/json", unsupportedEffort
				if len(sent) > 1 {
					status = 200
					answer = `{"id":"test","output_text":"hello"}`
					if stream {
						media = "text/event-stream"
						answer = "data: " + answer + "\n\ndata: [DONE]\n\n"
					}
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(answer))}, nil
			})
			for range 2 {
				w := httptest.NewRecorder()
				if err := g.cloud(w, req, k, d, []byte(original), time.Now(), stream); err != nil || w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
					t.Fatal(w.Code, w.Body, err)
				}
			}
			if strings.Join(sent, ",") != "xhigh,high,high" {
				t.Fatal(sent)
			}
			// Neither a direct request nor another provider should reuse that scale.
			other := d
			other.provider++
			for _, variant := range []deployment{other, d} {
				if variant.provider == d.provider {
					req.Header.Del(credentials.SelectionHeader)
				}
				_, out := g.prepareSelectedEffort(req, &k, variant, []byte(original))
				if string(out) != original {
					t.Errorf("adaptation leaked across requests: %s", out)
				}
			}
		})
	}
}

func TestTruncatedEffortRejection(t *testing.T) {
	body := io.MultiReader(strings.NewReader(unsupportedEffort), iotest.ErrReader(io.ErrUnexpectedEOF))
	res := &http.Response{Body: io.NopCloser(body), StatusCode: 400, Header: make(http.Header)}
	defer func() { res.Body.Close() }()
	if s := providerEffortRejection(res); len(s) != 0 {
		t.Fatal("learned from a truncated response")
	}
	if data, err := io.ReadAll(res.Body); string(data) != unsupportedEffort || err != io.ErrUnexpectedEOF {
		t.Fatalf("replayed %q, err=%v", data, err)
	}
}

func TestEffortValidationOnly(t *testing.T) {
	for _, tc := range []struct {
		code  int
		input string
		retry bool
	}{
		{400, unsupportedEffort, true},
		{422, `{"error":{"param":"reasoning.effort","message":"effort. Supported levels: high"}}`, true},
		{500, `{"message":"reasoning effort. Supported types are low, high"}`, true},
		{400, `{"error":{"param":"verbosity","message":"invalid verbosity 'effort'. Supported levels: high"}}`, false},
		{429, unsupportedEffort, false}, {503, unsupportedEffort, false}, {504, unsupportedEffort, false},
		{400, `{"tool_usage":{},"message":"effort supported levels: high"}`, false},
		{400, `{"choices":[],"message":"effort supported levels: high"}`, false},
		{400, `{"output":[],"message":"effort supported levels: high"}`, false},
		{400, `{"data":[],"message":"effort supported levels: high"}`, false},
		{400, `{"response":{},"message":"effort supported levels: high"}`, false},
		{400, `{"usageMetadata":{},"message":"effort supported levels: high"}`, false},
	} {
		res := &http.Response{StatusCode: tc.code, Body: io.NopCloser(strings.NewReader(tc.input))}
		s := providerEffortRejection(res)
		got, err := io.ReadAll(res.Body)
		res.Body.Close()
		if (len(s) > 0) != tc.retry || err != nil || string(got) != tc.input {
			t.Errorf("%d %s: %v %v", tc.code, tc.input, s, err)
		}
	}
}

func TestTranslatedEffortUsesProviderDialect(t *testing.T) {
	const secret = "synthetic"
	t.Setenv("LOGOS_INTERNAL_SECRET", secret)
	g := relayTestGateway(t)
	d := deployment{name: "example", model: 8, provider: 2, dialect: fromResponses}
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	k := gatewayKey{id: 2}
	req.Header.Set(credentials.SelectionHeader, credentials.SelectionTag(k.id, d.name, secret))
	outbound := fromMessageRequest(document{"thinking": document{"type": "enabled"}}, true, d.name, req.URL)
	body := []byte(compactValue(outbound))
	first, _ := g.prepareSelectedEffort(req, &k, d, body)
	if first == nil || k.reasoningEffort != "medium" {
		t.Fatal("missing translated effort")
	}
	g.effortScales.Learn(first.target, validationScale(parseObject([]byte(unsupportedEffort))))
	_, next := g.prepareSelectedEffort(req, &k, d, body)
	if k.reasoningEffort != "high" || reasoningEffort(parseObject(next)) != "high" {
		t.Fatal("learned scale was not applied")
	}
	d.model++
	_, other := g.prepareSelectedEffort(req, &k, d, body)
	if string(other) != string(body) {
		t.Fatal("a new model inherited an old scale")
	}
}
