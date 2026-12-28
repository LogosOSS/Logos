package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const searchPage = `<html><div>
<a class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fdocs.example%2F">Go &amp; <b>Python</b></a>
<a class="result__snippet">Original description</a>
<a class="result__a" href="https://docs.example/">Duplicate</a>
<a class="result__snippet">Duplicate description</a>
<a class="result__a" href="javascript:invalid">Invalid</a>
<a class="result__snippet">Unrelated description</a>
<a class="result__a" href="//example.org/">Second</a>
<a class="result__snippet">Other text</a>
</div></html>`

func mockSearchTransport(t *testing.T, handle func(*http.Request) (*http.Response, error)) {
	t.Helper()
	original := searchClient
	t.Cleanup(func() { searchClient = original })
	// Keep the production redirect and timeout settings. Only replace the network.
	client := *original
	client.Transport = roundTrip(handle)
	searchClient = &client
}

func searchHTTPReply(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"text/html"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestSearchEndpointParsesResultsWithoutLeakingCredentials(t *testing.T) {
	calls := 0
	mockSearchTransport(t, func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != "GET" || req.URL.Host != "html.duckduckgo.com" || req.URL.Path != "/html/" || req.URL.Query().Get("q") != "Go & Python" || req.Header.Get("Authorization") != "" {
			t.Fatalf("invalid search request: %s %v", req.URL, req.Header)
		}
		return searchHTTPReply(200, searchPage), nil
	})
	r := httptest.NewRequest("POST", "/v1/web-search", nil)
	r.Header.Set("Authorization", "Bearer caller")
	w := httptest.NewRecorder()
	g := Gateway{}
	if !g.serveWebSearch(w, r, []byte(`{"query":" Go & Python ","max_results":1}`)) || w.Code != 200 {
		t.Fatalf("search returned %d: %s", w.Code, w.Body)
	}
	doc := decodeDoc(w.Body.Bytes())
	hits := arr(doc["results"])
	if calls != 1 || doc["source"] != "DuckDuckGo" || doc["query"] != "Go & Python" || len(hits) != 1 {
		t.Fatalf("wrong search result: %v", doc)
	}
	top := obj(hits[0])
	if top["url"] != "https://docs.example/" || top["snippet"] != "Original description" || top["title"] != "Go & Python" {
		t.Fatalf("wrong search metadata: %v", top)
	}
}

func TestSearchToolDiscoveryAndExecution(t *testing.T) {
	a, _ := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 1, nil })
	g := Gateway{admission: a}
	calls := 0
	mockSearchTransport(t, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Query().Get("q") != "Go & Python" || r.Header.Get("Authorization") != "" {
			t.Fatalf("unexpected search request: %s %v", r.URL, r.Header)
		}
		return searchHTTPReply(200, searchPage), nil
	})
	request := func(method, path, body string) document {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer caller")
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body)
		}
		return decodeDoc(w.Body.Bytes())
	}
	for _, tc := range []struct {
		prefix, body string
		count        int
	}{
		{"/v1", `{"query":" Go & Python ","max_results":1}`, 1},
		{"/openai", `{"query":"Go & Python","maxResults":1}`, 1},
		{"/openai/v1", `{"query":"Go & Python","maxResults":20}`, 2},
	} {
		list := request("GET", tc.prefix+"/search/tools", "")
		tools := arr(list["data"])
		if list["object"] != "list" || len(tools) != 1 || obj(tools[0])["search_provider"] != "duckduckgo" {
			t.Fatalf("unexpected tool list: %v", list)
		}
		path := tc.prefix + "/search/" + str(obj(tools[0])["search_tool_name"])
		reply := request("POST", path, tc.body)
		hits := arr(reply["results"])
		if reply["object"] != "search" || len(hits) != tc.count {
			t.Fatalf("unexpected search response: %v", reply)
		}
		hit := obj(hits[0])
		if hit["title"] != "Go & Python" || hit["url"] != "https://docs.example/" || hit["snippet"] != "Original description" {
			t.Fatalf("unexpected result: %v", hit)
		}
	}
	if calls != 3 {
		t.Fatalf("expected one lookup per search, got %d", calls)
	}
}

func TestSearchToolRejectsInvalidRequestsBeforeLookup(t *testing.T) {
	a, _ := newTestKeyAdmission(t, func(context.Context, string) (int64, error) { return 1, nil })
	g := Gateway{admission: a}
	mockSearchTransport(t, func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid request reached the search service")
		return nil, nil
	})
	const search = "/v1/search/" + searchToolName
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{"GET", "/v1/search/tools", "", 401},
		{"GET", "/v1/model/info", "", 401},
		{"POST", search, `{"query":"private"}`, 401},
		{"POST", "/v1/search/tools", "", 405},
		{"GET", search, "", 405},
		{"POST", "/v1/search/unknown", `{"query":"test"}`, 404},
		{"GET", "/v1/v1/search/tools", "", 404},
		{"POST", "/v1/v1/search/" + searchToolName, `{"query":"test"}`, 404},
		{"GET", "/openai/v1/v1/search/tools", "", 404},
		{"POST", "/openai/v1/v1/search/" + searchToolName, `{"query":"test"}`, 404},
		{"POST", "/v1/v1/web-search", `{"query":"test"}`, 404},
		{"POST", search, `{"query":"a"}{}`, 422},
		{"POST", search, `{"query":true}`, 422},
		{"POST", search, `{"query":"   "}`, 422},
		{"POST", search, `{"query":"a","maxResults":21}`, 422},
		{"POST", search, `{"query":"a","max_results":0}`, 422},
		{"POST", search, `{"query":"a","max_results":2,"maxResults":1}`, 422},
		{"POST", "/v1/web-search", `{"query":"a","max_results":11}`, 422},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.status != 401 {
			r.Header.Set("Authorization", "Bearer caller")
		}
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Errorf("%s %s %s: expected %d, got %d", tc.method, tc.path, tc.body, tc.status, w.Code)
		}
	}
}

func TestSearchEndpointSignalsSearchProviderFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		page   string
		want   int
	}{
		{"empty", 200, `<div class="no-results">Nothing</div>`, 200},
		{"throttled", 429, "", 503},
		{"challenge", 200, `<form action="/anomaly.js"></form>`, 503},
		{"invalid-markup", 200, `<html>Proxy error</html>`, 503},
		{"oversized", 200, strings.Repeat("x", 1_000_001), 503},
		{"network-error", 0, "", 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mockSearchTransport(t, func(req *http.Request) (*http.Response, error) {
				if tc.status == 0 {
					return nil, errors.New("search unavailable")
				}
				return searchHTTPReply(tc.status, tc.page), nil
			})
			w := httptest.NewRecorder()
			new(Gateway).serveWebSearch(w, httptest.NewRequest("POST", "/v1/web-search", nil), []byte(`{"query":"query"}`))
			if w.Code != tc.want {
				t.Fatalf("HTTP %d: %s", w.Code, w.Body)
			}
			if tc.want == 200 && !strings.Contains(w.Body.String(), `"results":[]`) {
				t.Fatalf("empty search response %s", w.Body)
			}
		})
	}
}

func TestMessageSearchModelTurnThroughCloudRelay(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, status := range []int{200, 429} {
			t.Run(fmt.Sprintf("stream=%t/status=%d", stream, status), func(t *testing.T) {
				db := sql.OpenDB(&priceStub{})
				t.Cleanup(func() { db.Close() })
				a := newAdmission(db, "")
				// This test exercises the model and tool turns with a previously admitted
				// uncapped key. Database settlement is covered by the PostgreSQL suite.
				a.config.reservation = 0
				a.snapshots.ttl = time.Hour
				a.snapshots.entries[budgetKey{scope: "limit-key", id: 1}] = &budgetEntry{loaded: time.Now()}
				a.caps.blocked.Store(&providerLease{expires: time.Now().Add(time.Hour)})
				g := &Gateway{db: db, admission: a}
				mockSearchTransport(t, func(*http.Request) (*http.Response, error) { return searchHTTPReply(200, searchPage), nil })
				turns := 0
				g.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					turns++
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					turn := decodeDoc(raw)
					if req.URL.Path != "/v1/messages" || bodyStream(parseObject(raw)) {
						t.Errorf("unexpected model turn: %s %s", req.URL, raw)
					}
					var reply string
					switch {
					case status != 200:
						reply = `{"type":"error","error":{"type":"rate_limit_error","message":"provider busy"}}`
					case turns == 1:
						reply = `{"id":"msg_1","type":"message","content":[{"type":"tool_use","name":"web_search","id":"toolu_1","input":{"query":"term"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":4}}`
					default:
						if !strings.Contains(compactValue(turn["messages"]), "Original description") {
							t.Errorf("missing search result in model follow-up: %s", raw)
						}
						reply = `{"id":"msg_2","type":"message","content":[{"type":"text","text":"Final answer"}],"stop_reason":"end_turn","usage":{"input_tokens":7,"output_tokens":2}}`
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
				})
				body := fmt.Appendf(nil, `{"model":"unit","messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search"}],"stream":%t}`, stream)
				d := deployment{model: 1, provider: 2, name: "unit", kind: "cloud", cloudKind: "anthropic", base: "https://provider.test"}
				r := httptest.NewRequest("POST", "/v1/messages", nil)
				w := httptest.NewRecorder()
				if !g.serveMessageSearch(w, r, gatewayKey{id: 1}, admissionPolicy{}, d, parseObject(body), body, nil) {
					t.Fatal("request went unhandled")
				}
				if status == 429 {
					if turns != 1 || (!stream && w.Code != 429) || !strings.Contains(w.Body.String(), "provider busy") {
						t.Fatalf("lost provider error: %d %s", w.Code, w.Body)
					}
					if stream && !strings.Contains(w.Body.String(), "event: error") {
						t.Fatal(w.Body)
					}
					return
				}
				if turns != 2 || w.Code != 200 || !strings.Contains(w.Body.String(), "Final answer") || !strings.Contains(w.Body.String(), `"web_search_requests":1`) {
					t.Fatalf("unexpected tool execution: %d turns, %d %s", turns, w.Code, w.Body)
				}
				if stream {
					for _, name := range []string{"message_start", "content_block_start", "content_block_stop", "message_delta", "message_stop"} {
						if !strings.Contains(w.Body.String(), "event: "+name) {
							t.Errorf("missing %s", name)
						}
					}
				} else {
					answer := decodeDoc(w.Body.Bytes())
					usage := obj(answer["usage"])
					if number(usage["input_tokens"]) != 12 || number(usage["output_tokens"]) != 6 || len(arr(answer["content"])) != 3 {
						t.Fatalf("missing turn accounting: %s", w.Body)
					}
				}
			})
		}
	}
}

func TestSearchTurnCancellationDoesNotSubmitModelWork(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	status, answer := searchTurns(ctx, document{}, document{}, func(document) (int, document) { t.Fatal("cancelled model request"); return 0, nil }, nil)
	if status != 499 || answer["type"] != "error" {
		t.Fatalf("cancelled search returned %d, %v", status, answer)
	}
}

func TestLocalSearchDelegatesScopedTurns(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, named := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/named=%t", stream, named), func(t *testing.T) {
				var turns int
				d := deployment{}
				if named {
					d = deployment{model: 7, provider: 9, name: "fixture", kind: "logosnode", localCandidates: []int{9, 10}}
				}
				local, err := orchestratorProxy("http://orchestrator.test")
				if err != nil {
					t.Fatal(err)
				}
				local.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					turns++
					b, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					pin := req.Header.Get(localDeploymentHeader)
					if req.Header.Get("Authorization") != "Bearer fixture" || req.URL.Path != "/v1/messages" || strings.Contains(string(b), "web_search_20250305") || bodyStream(parseObject(b)) || named && pin != "7/~9,10" || !named && pin != "" {
						t.Errorf("incorrect local turn: %s %q %s", req.URL, pin, b)
					}
					switch turns {
					case 1:
						return searchHTTPReply(200, `{"type":"message","content":[{"type":"tool_use","id":"fixture","name":"web_search","input":{"query":"term"}}],"stop_reason":"tool_use","usage":{"input_tokens":2,"output_tokens":1}}`), nil
					case 2:
						if !strings.Contains(string(b), "Original description") {
							t.Error("search evidence missing")
						}
						return searchHTTPReply(200, `{"type":"message","content":[{"type":"text","text":"Local answer"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`), nil
					default:
						t.Error("unbounded search turns")
						return searchHTTPReply(500, `{}`), nil
					}
				})
				mockSearchTransport(t, func(*http.Request) (*http.Response, error) { return searchHTTPReply(200, searchPage), nil })
				g := Gateway{local: local}
				body := fmt.Appendf(nil, `{"model":"fixture","stream":%t,"messages":[{"role":"user","content":"search"}],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, stream)
				r := httptest.NewRequest("POST", "/v1/messages", nil)
				r.Header.Set("Authorization", "Bearer fixture")
				r.Header.Set(localDeploymentHeader, "bogus")
				w := httptest.NewRecorder()
				if !g.serveMessageSearch(w, r, gatewayKey{id: 1}, admissionPolicy{}, d, parseObject(body), body, nil) || w.Code != 200 || turns != 2 || !strings.Contains(w.Body.String(), "Local answer") || !strings.Contains(w.Body.String(), `"web_search_requests":1`) || stream != strings.Contains(w.Body.String(), "event: message_stop") {
					t.Fatalf("local turns=%d, HTTP %d: %s", turns, w.Code, w.Body)
				}
			})
		}
	}
}
