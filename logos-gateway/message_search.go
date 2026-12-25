package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type searchHit struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}
type searchFunc func(context.Context, string) ([]searchHit, error)

var searchSlots = make(chan struct{}, 4)
var searchClient = &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func limitedRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) > maxLen {
		r = r[:maxLen]
	}
	return string(r)
}
func searchAddress(href string) string {
	u, err := url.Parse(href)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if u.Path == "/l/" && (host == "" || host == "duckduckgo.com" || host == "html.duckduckgo.com") {
		u, err = url.Parse(u.Query().Get("uddg"))
		if err != nil {
			return ""
		}
	}
	if u.Scheme == "" && strings.HasPrefix(href, "//") {
		u.Scheme = "https"
	}
	host = strings.ToLower(u.Hostname())
	if host == "" || host == "duckduckgo.com" || strings.HasSuffix(host, ".duckduckgo.com") || (u.Scheme != "https" && u.Scheme != "http") || len(u.String()) > 2048 {
		return ""
	}
	return u.String()
}
func parseSearchResults(raw []byte) ([]searchHit, error) {
	if bytes.Contains(raw, []byte("anomaly-modal")) || bytes.Contains(raw, []byte("anomaly.js")) {
		return nil, errors.New("search provider requested a challenge")
	}
	dec := xml.NewDecoder(bytes.NewReader(raw))
	dec.Strict = false
	dec.AutoClose = xml.HTMLAutoClose
	dec.Entity = xml.HTMLEntity
	var hits []searchHit
	seen := map[string]bool{}
	empty := false
	field, address := "", ""
	depth, fieldDepth := 0, 0
	currentHit := -1
	var buf strings.Builder
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch tag := tok.(type) {
		case xml.StartElement:
			depth++
			class, href := "", ""
			for _, a := range tag.Attr {
				if a.Name.Local == "class" {
					class = a.Value
				}
				if a.Name.Local == "href" {
					href = a.Value
				}
			}
			classes := strings.Fields(class)
			if slices.Contains(classes, "no-results") {
				empty = true
			}
			if tag.Name.Local == "a" && slices.Contains(classes, "result__a") {
				currentHit = -1
				field, fieldDepth, address = "title", depth, searchAddress(href)
				buf.Reset()
			} else if slices.Contains(classes, "result__snippet") {
				field, fieldDepth = "snippet", depth
				buf.Reset()
			}
		case xml.CharData:
			if field != "" {
				buf.Write(tag)
			}
		case xml.EndElement:
			if depth == fieldDepth && field != "" {
				value := strings.Join(strings.Fields(buf.String()), " ")
				if field == "title" && address != "" && value != "" && !seen[address] {
					seen[address] = true
					if len(hits) == 10 {
						return hits, nil
					}
					currentHit = len(hits)
					hits = append(hits, searchHit{Title: limitedRunes(value, 300), URL: address})
				} else if field == "snippet" && currentHit >= 0 {
					hits[currentHit].Snippet = limitedRunes(value, 1000)
					if len(hits) >= 10 {
						return hits, nil
					}
				}
				field = ""
			}
			depth--
		}
	}
	if !empty && len(hits) == 0 {
		return nil, errors.New("unrecognized search response")
	}
	return hits, nil
}
func fetchSearch(ctx context.Context, query string) ([]searchHit, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	select {
	case searchSlots <- struct{}{}:
		defer func() { <-searchSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://html.duckduckgo.com/html/?"+url.Values{"q": {query}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; LogosSearch)")
	resp, err := searchClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("search provider unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1_000_001))
	if err != nil || len(raw) > 1_000_000 {
		return nil, errors.New("search response unavailable")
	}
	return parseSearchResults(raw)
}
func allowedDomain(address string, domains []any) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, v := range domains {
		d := strings.SplitN(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(str(v))), "www."), "/", 2)[0]
		if d != "" && (host == d || strings.HasSuffix(host, "."+d)) {
			return true
		}
	}
	return false
}
func searchFailure(code, msg string) (any, string) {
	return document{"type": "web_search_tool_result_error", "error_code": code}, msg
}
func searchResult(ctx context.Context, tool, input document, lookup searchFunc) (any, string) {
	query := limitedRunes(strings.TrimSpace(str(input["query"])), 500)
	if query == "" {
		return searchFailure("invalid_tool_input", "Error: no query.")
	}
	allow, block := arr(tool["allowed_domains"]), arr(tool["blocked_domains"])
	if len(allow) == 1 {
		query = "site:" + str(allow[0]) + " " + query
	}
	hits, err := lookup(ctx, query)
	if err != nil {
		return searchFailure("unavailable", "Error: web search is unavailable.")
	}
	result := []any{}
	filtered := []searchHit{}
	for _, hit := range hits {
		if len(allow) > 0 && !allowedDomain(hit.URL, allow) || allowedDomain(hit.URL, block) {
			continue
		}
		filtered = append(filtered, hit)
		result = append(result, document{"type": "web_search_result", "url": hit.URL, "title": hit.Title, "encrypted_content": base64.StdEncoding.EncodeToString([]byte(hit.Snippet)), "page_age": nil})
	}
	if len(result) == 0 {
		return result, "No results."
	}
	return result, compactValue(filtered)
}
func historyForSearch(messages any) []any {
	result := []any{}
	emit := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(result); n > 0 && obj(result[n-1])["role"] == role {
			m := obj(result[n-1])
			m["content"] = append(arr(m["content"]), blocks...)
			return
		}
		result = append(result, document{"role": role, "content": blocks})
	}
	for _, item := range arr(messages) {
		m := obj(item)
		role := str(m["role"])
		if role != "assistant" {
			emit(role, parts(m["content"]))
			continue
		}
		var pending []any
		for _, value := range parts(m["content"]) {
			b := obj(value)
			switch b["type"] {
			case "server_tool_use":
				pending = append(pending, document{"type": "tool_use", "id": b["id"], "name": b["name"], "input": b["input"]})
			case "web_search_tool_result":
				emit("assistant", pending)
				pending = nil
				var hits []searchHit
				for _, v := range arr(b["content"]) {
					h := obj(v)
					snippet, err := base64.StdEncoding.DecodeString(str(h["encrypted_content"]))
					if err != nil {
						snippet = nil
					}
					hits = append(hits, searchHit{str(h["title"]), str(h["url"]), string(snippet)})
				}
				text := "No results."
				if len(hits) > 0 {
					text = compactValue(hits)
				} else if v := obj(b["content"]); v != nil {
					text = "Error: " + firstText(v["error_code"], "unavailable")
				}
				emit("user", []any{document{"type": "tool_result", "tool_use_id": b["tool_use_id"], "content": text}})
			case "text":
				pending = append(pending, textPart(str(b["text"])))
			default:
				pending = append(pending, b)
			}
		}
		emit("assistant", pending)
	}
	return result
}
func searchTurns(ctx context.Context, m, tool document, call func(document) (int, document), lookup searchFunc) (int, document) {
	name := firstText(tool["name"], "web_search")
	maxUses := int64(5)
	if tool["max_uses"] != nil {
		maxUses = max(0, min(5, number(tool["max_uses"])))
	}
	tools := []any{}
	for _, raw := range arr(m["tools"]) {
		t := obj(raw)
		if !strings.HasPrefix(str(t["type"]), "web_search_") {
			tools = append(tools, t)
		}
	}
	tools = append(tools, document{"name": name, "description": "Search the web for titles, URLs and snippets relevant to the query.", "input_schema": document{"type": "object", "properties": document{"query": document{"type": "string"}}, "required": []string{"query"}}})
	m["tools"] = tools
	m["stream"] = false
	m["messages"] = historyForSearch(m["messages"])
	usage := document{"input_tokens": int64(0), "output_tokens": int64(0)}
	var cost float64
	content := []any{}
	var body document
	var searches int64
	for range maxUses + 2 {
		if ctx.Err() != nil {
			return 499, document{"type": "error", "error": document{"type": "api_error", "message": "Client disconnected"}}
		}
		status, b := call(m)
		body = b
		if status != 200 || b == nil || b["type"] == "error" {
			if status == 200 {
				status = 502
			}
			return status, b
		}
		u := obj(b["usage"])
		for _, k := range []string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
			if u[k] != nil {
				usage[k] = number(usage[k]) + number(u[k])
			}
		}
		if raw, ok := u["cost"].(json.Number); ok {
			v, _ := raw.Float64()
			cost += v
			usage["cost"] = cost
			usage["cost_currency"] = "USD"
		}
		blocks := parts(b["content"])
		follow := []any{}
		clientTool := false
		for _, raw := range blocks {
			block := obj(raw)
			if block["type"] != "tool_use" || block["name"] != name {
				content = append(content, block)
				if block["type"] == "tool_use" {
					clientTool = true
				}
				continue
			}
			id := prefixedID(strings.TrimPrefix(str(block["id"]), "toolu_"), "srvtoolu_")
			content = append(content, document{"type": "server_tool_use", "id": id, "name": name, "input": block["input"]})
			res, text := searchFailure("max_uses_exceeded", "Error: the search limit for this request is reached. Answer with what you have.")
			if searches < maxUses {
				searches++
				res, text = searchResult(ctx, tool, obj(block["input"]), lookup)
			}
			content = append(content, document{"type": "web_search_tool_result", "tool_use_id": id, "content": res})
			follow = append(follow, document{"type": "tool_result", "tool_use_id": block["id"], "content": text})
		}
		if len(follow) == 0 || clientTool {
			break
		}
		m["messages"] = append(arr(m["messages"]), document{"role": "assistant", "content": blocks}, document{"role": "user", "content": follow})
		if c := obj(m["tool_choice"]); c["type"] == "any" || c["type"] == "tool" {
			m["tool_choice"] = document{"type": "auto"}
		}
	}
	stop := firstText(body["stop_reason"], "end_turn")
	if stop == "tool_use" && !slices.ContainsFunc(content, func(v any) bool { return obj(v)["type"] == "tool_use" }) {
		stop = "end_turn"
	}
	usage["server_tool_use"] = document{"web_search_requests": searches}
	return 200, document{"id": prefixedID(str(body["id"]), "msg_"), "model": firstText(body["model"], m["model"]), "role": "assistant", "type": "message", "content": content, "stop_reason": stop, "stop_sequence": body["stop_sequence"], "usage": usage}
}

type searchTurnResponse struct {
	headers http.Header
	status  int
	body    bytes.Buffer
}

func (w *searchTurnResponse) Header() http.Header { return w.headers }
func (w *searchTurnResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *searchTurnResponse) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	if int64(w.body.Len()+len(p)) > limit {
		return 0, errors.New("model turn exceeds response limit")
	}
	return w.body.Write(p)
}
func (w *searchTurnResponse) Flush() {}

const searchToolName = "logos-search"

func (g *Gateway) serveWebSearch(w http.ResponseWriter, r *http.Request, body []byte) bool {
	path := normalizedPath(r.URL.Path)
	// OpenClient appends v1/search/... even when its configured base ends in /v1.
	if strings.HasPrefix(path, "/v1/v1/search/") {
		path = strings.TrimPrefix(path, "/v1")
	}
	switch path {
	case "/v1/search/tools":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", "GET")
			reject(w, "Method not allowed", 405)
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(document{"object": "list", "data": []document{
			{"search_tool_name": searchToolName, "search_provider": "duckduckgo"},
		}})
		return true
	case "/v1/web-search", "/v1/search/" + searchToolName:
		// Both routes use the same bounded search client.
	default:
		return false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		reject(w, "Method not allowed", 405)
		return true
	}
	liteLLM := path != "/v1/web-search"
	q, n, err := searchParameters(body, liteLLM)
	if err != nil {
		reject(w, err.Error(), 422)
		return true
	}
	hits, err := fetchSearch(r.Context(), q)
	if err != nil {
		reject(w, "Web search is unavailable", 503)
		return true
	}
	if int64(len(hits)) > n {
		hits = hits[:n]
	}
	if hits == nil {
		hits = []searchHit{}
	}
	w.Header().Set("Content-Type", "application/json")
	if liteLLM {
		_ = json.NewEncoder(w).Encode(document{"object": "search", "results": hits})
	} else {
		_ = json.NewEncoder(w).Encode(document{"query": q, "source": "DuckDuckGo", "results": hits})
	}
	return true
}

func searchParameters(body []byte, liteLLM bool) (string, int64, error) {
	if !json.Valid(body) {
		return "", 0, errors.New("invalid search request")
	}
	params := decodeDoc(body)
	query := strings.TrimSpace(str(params["query"]))
	if query == "" || len([]rune(query)) > 500 {
		return "", 0, errors.New("query must contain 1 to 500 characters")
	}
	n, limit := int64(5), int64(10)
	maxResults, supplied := params["max_results"]
	if liteLLM {
		// The client can request up to 20 results. The source can return fewer.
		n, limit = 10, 20
		if clientMax, ok := params["maxResults"]; ok {
			if supplied {
				return "", 0, errors.New("specify only one result limit")
			}
			maxResults, supplied = clientMax, true
		}
	}
	if supplied {
		n = number(maxResults)
	}
	if n < 1 || n > limit {
		return "", 0, fmt.Errorf("max_results must be 1 to %d", limit)
	}
	return query, n, nil
}

func mayHaveSearchTool(raw []byte) bool {
	// JSON allows any character in a tool type to be escaped.
	return bytes.Contains(raw, []byte("web_search_")) || bytes.Contains(raw, []byte(`\u`))
}

func (g *Gateway) serveMessageSearch(w http.ResponseWriter, r *http.Request, k gatewayKey, policy admissionPolicy, d deployment, fields object, body []byte, renew func(*http.Request) *admissionFailure) bool {
	if !mayHaveSearchTool(fields["tools"]) {
		return false
	}
	m := decodeDoc(body)
	var tool document
	for _, raw := range arr(m["tools"]) {
		if t := obj(raw); strings.HasPrefix(str(t["type"]), "web_search_") {
			tool = t
			break
		}
	}
	if tool == nil {
		return false
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	turnRequest := r.Clone(ctx)
	continuation := false
	call := func(request document) (status int, answer document) {
		// A relay aborts an already-committed client stream on a transport error.
		// Here that "client" is an in-process subrequest, not the outer connection.
		defer func() {
			if err := recover(); err != nil {
				if err != http.ErrAbortHandler {
					panic(err)
				}
				status = 502
				answer = nil
			}
		}()
		raw, e := json.Marshal(request)
		if e != nil {
			return 400, nil
		}
		capture := &searchTurnResponse{headers: http.Header{}}
		if d.direct() {
			g.forwardNamed(capture, turnRequest, k, policy, d, parseObject(raw), raw, time.Now(), "messages")
		} else {
			local := turnRequest.Clone(ctx)
			if continuation && renew != nil {
				if denied := renew(local); denied != nil {
					return denied.status, document{"type": "error", "error": document{"type": "api_error", "message": denied.message}}
				}
			}
			continuation = true
			local.Body = io.NopCloser(bytes.NewReader(raw))
			local.ContentLength = int64(len(raw))
			local.Header.Del("Content-Length")
			local.Header.Set("Content-Type", "application/json")
			if d.model != 0 {
				g.proxySelectedLocal(capture, local, d)
			} else {
				g.proxyLocal(capture, local)
			}
		}
		return capture.status, decodeDoc(capture.body.Bytes())
	}
	if !bodyStream(fields) {
		status, answer := searchTurns(r.Context(), m, tool, call, fetchSearch)
		if answer == nil {
			answer = document{"type": "error", "error": document{"type": "api_error", "message": "Model turn unavailable"}}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(answer)
		return true
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	stream := &dialectStream{d: deployment{dialect: fromChat}, dst: &streamWriter{w: w, client: r.Context()}, usage: document{}, index: map[string]int{}}
	stream.start(document{"model": d.name})
	result := make(chan document, 1)
	finished := make(chan struct{})
	defer func() { cancel(); <-finished }()
	// Model turns and search are often slower than streaming-proxy idle timeouts.
	// Only the handler writes to the client; a stopped request cancels its turn.
	go func() {
		defer close(finished)
		defer func() {
			if recover() != nil {
				select {
				case result <- nil:
				default:
				}
			}
		}()
		_, answer := searchTurns(ctx, m, tool, call, fetchSearch)
		result <- answer
	}()
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return true
		case <-tick.C:
			stream.event("ping", document{})
		case answer := <-result:
			if answer == nil || answer["type"] == "error" {
				detail := obj(answer["error"])
				stream.event("error", document{"error": document{"type": firstText(detail["type"], "api_error"), "message": firstText(detail["message"], "Model turn unavailable")}})
				return true
			}
			stream.searchAnswer(answer)
			return true
		}
	}
}

// A Messages SDK builds its final message from the block deltas of a streamed answer.
func (s *dialectStream) searchAnswer(answer document) {
	for i, raw := range arr(answer["content"]) {
		block := obj(raw)
		start := block
		var delta document
		switch block["type"] {
		case "text":
			start = textPart("")
			delta = document{"type": "text_delta", "text": str(block["text"])}
		case "thinking":
			start = document{"type": "thinking", "thinking": "", "signature": ""}
			delta = document{"type": "thinking_delta", "thinking": str(block["thinking"])}
		case "tool_use", "server_tool_use":
			start = maps.Clone(block)
			start["input"] = document{}
			input := obj(block["input"])
			if input == nil {
				input = document{}
			}
			delta = document{"type": "input_json_delta", "partial_json": compactValue(input)}
		}
		s.event("content_block_start", document{"index": i, "content_block": start})
		if delta != nil {
			s.event("content_block_delta", document{"index": i, "delta": delta})
		}
		if block["type"] == "thinking" && str(block["signature"]) != "" {
			s.event("content_block_delta", document{"index": i, "delta": document{"type": "signature_delta", "signature": block["signature"]}})
		}
		s.event("content_block_stop", document{"index": i})
	}
	s.event("message_delta", document{"delta": document{"stop_reason": answer["stop_reason"], "stop_sequence": answer["stop_sequence"]}, "usage": answer["usage"]})
	s.event("message_stop", document{})
}
