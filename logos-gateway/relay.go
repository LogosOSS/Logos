package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"logos.local/gateway/billingcounts"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	chunkBytes       = 8192
	maxQueuedChunks  = 1024
	jsonCaptureLimit = 1 << 20
	sseLineLimit     = 256 << 10
)

func copyHeaders(to, from http.Header) {
	nominated := map[string]bool{}
	for name, values := range from {
		if strings.EqualFold(name, "Connection") {
			for _, value := range values {
				for token := range strings.SplitSeq(value, ",") {
					nominated[strings.ToLower(strings.TrimSpace(token))] = true
				}
			}
		}
	}
	for name, values := range from {
		key := strings.ToLower(name)
		switch key {
		case "connection", "keep-alive", "proxy-connection", "proxy-authenticate", "proxy-authorization", "te", "trailer",
			"transfer-encoding", "upgrade", "host", "content-length", "http2-settings", "expect",
			"x-logos-agent-inference", "x-logos-agent-relay-secret", "x-logos-agent-token", "x-logos-gateway-local-deployment":
			continue
		}
		if nominated[key] || (strings.HasPrefix(key, "access-control-") && to.Get(name) != "") {
			continue
		}
		if key == "vary" && to.Get("Vary") != "" {
			// Preserve the gateway's Vary: Origin alongside upstream cache keys.
			for _, value := range values {
				to.Add("Vary", value)
			}
			continue
		}
		to[http.CanonicalHeaderKey(name)] = append([]string(nil), values...)
	}
}

type readChunk struct {
	data    []byte
	arrival time.Time
	err     error
}

type upstreamReader struct {
	ctx         context.Context
	chunks      <-chan *readChunk
	current     []byte
	first, last time.Time
	err         error
	latest      atomic.Pointer[time.Time]
}

// Read independently of downstream writes. Each read is timestamped before
// waiting on the bounded 8 MiB queue, so slow clients don't shift provider time.
func readUpstream(ctx context.Context, body io.Reader) *upstreamReader {
	chunks := make(chan *readChunk, maxQueuedChunks)
	r := &upstreamReader{ctx: ctx, chunks: chunks}
	go func() {
		defer close(chunks)
		buf := make([]byte, chunkBytes)
		for {
			n, err := body.Read(buf)
			if n == 0 && err == nil {
				continue
			}
			chunk := &readChunk{data: bytes.Clone(buf[:n]), arrival: time.Now(), err: err}
			r.latest.Store(&chunk.arrival)
			select {
			case chunks <- chunk:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	return r
}

func (r *upstreamReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.ctx); err != nil {
		return 0, err
	}
	if len(r.current) == 0 {
		if r.err != nil {
			return 0, r.err
		}
		select {
		case <-r.ctx.Done():
			return 0, context.Cause(r.ctx)
		case item, ok := <-r.chunks:
			if !ok {
				return 0, io.EOF
			}
			r.current, r.last, r.err = item.data, item.arrival, item.err
			if r.first.IsZero() && len(r.current) > 0 {
				r.first = item.arrival
			}
		}
	}
	n := copy(p, r.current)
	r.current = r.current[n:]
	if len(r.current) == 0 {
		return n, r.err
	}
	return n, nil
}

type streamWriter struct {
	w             http.ResponseWriter
	detached      bool
	client        context.Context
	onDisconnect  func()
	drainComplete *atomic.Bool
}

func (s *streamWriter) detach() {
	if !s.detached {
		s.detached = true
		if s.onDisconnect != nil {
			s.onDisconnect()
		}
	}
}
func (s *streamWriter) write(b []byte, flush bool) {
	if s.client != nil && s.client.Err() != nil {
		s.detach()
	}
	if s.detached {
		return
	}
	if len(b) > 0 {
		if _, err := s.w.Write(b); err != nil {
			s.detach()
			return
		}
	}
	if flush && http.NewResponseController(s.w).Flush() != nil {
		s.detach()
	}
}

func (g *Gateway) stream(ctx context.Context, d deployment, reader *upstreamReader, dst *streamWriter, c *capture, t *timing) error {
	c.eventStream = true
	if d.images != nil {
		return g.relayImages(ctx, d, c, t, reader, reader, imageStreamDestination{dst}, dst)
	}
	rd := bufio.NewReaderSize(reader, chunkBytes)
	var held []byte
	var translator *dialectStream
	if translated(d.dialect) {
		translator = newDialectStream(d, dst)
	}
	skipping := false
	for {
		part, err := rd.ReadSlice('\n')
		if skipping || len(held)+len(bytes.TrimSuffix(part, []byte("\n"))) > sseLineLimit {
			if translator != nil {
				c.providerError = "Provider event exceeds dialect translation limit"
				translator.fail("api_error", c.providerError)
				return nil
			}
			dst.write(held, false)
			held = nil
			dst.write(part, !errors.Is(err, bufio.ErrBufferFull))
			skipping = errors.Is(err, bufio.ErrBufferFull)
		} else if errors.Is(err, bufio.ErrBufferFull) {
			held = append(held, part...)
		} else if len(part) > 0 || len(held) > 0 {
			line := part
			if len(held) > 0 {
				line = append(held, part...)
				held = nil
			}
			text := bytes.TrimRight(line, "\r\n")
			trimmed := bytes.TrimSpace(text)
			switch {
			case len(trimmed) == 0:
				c.eventType = ""
			case bytes.HasPrefix(text, []byte("event:")):
				c.eventType = strings.TrimSpace(string(text[6:]))
				switch c.eventType {
				case "error", "response.failed", "response.error":
					c.providerError = "Provider stream reported " + c.eventType
				}
			case bytes.HasPrefix(trimmed, []byte("data:")):
				data := bytes.TrimSpace(trimmed[5:])
				if bytes.Equal(data, []byte("[DONE]")) {
					c.terminal = true
					if translator != nil {
						translator.finish()
					}
				} else if len(data) > 0 {
					enriched := g.observe(ctx, d, c, data, t, reader.last)
					if translator != nil {
						translator.frame(enriched, c.eventType)
					} else if !bytes.Equal(data, enriched) {
						offset := bytes.Index(line, data)
						dst.write(line[:offset], false)
						dst.write(enriched, false)
						line = line[offset+len(data):]
					}
				}
			}
			// A complete event or a caught-up pump should be visible to the client.
			if translator == nil {
				dst.write(line, len(trimmed) == 0 || (rd.Buffered() == 0 && len(reader.chunks) == 0))
			}
		}
		if c.final || c.terminal {
			if dst.drainComplete != nil {
				dst.drainComplete.Store(true)
			}
			if dst.detached || (dst.client != nil && dst.client.Err() != nil) {
				return nil
			}
		}
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			if errors.Is(err, io.EOF) {
				if translator != nil {
					translator.finish()
				}
				return nil
			}
			if translator != nil && (dst.client == nil || dst.client.Err() == nil) {
				c.providerError = "Provider stream interrupted"
				translator.fail("api_error", c.providerError)
				return nil
			}
			return err
		}
	}
}

// Network writes can fail before the request context notices the disconnect.
// One lifetime handles both signals and bounds the remaining provider read,
// including a provider that never emits another SSE frame.
var drainElapsed = errors.New("stream usage drain time elapsed")
var usageDrained = errors.New("provider usage drain complete")
var clientGone = errors.New("client disconnected")

// relayLogged marks a cloud relay failure that cloud() has already logged
// with its own diagnosis, so the shared failure log does not repeat it. Its
// Error string never surfaces the wrapped transport error, which can name
// the provider endpoint.
type relayLogged struct{ error }

func (e relayLogged) Error() string { return "relay failure logged" }
func (e relayLogged) Unwrap() error { return e.error }

func (g *Gateway) cloud(w http.ResponseWriter, r *http.Request, k gatewayKey, d deployment, body []byte, start time.Time, requestedStream bool) error {
	selected, body := g.prepareSelectedEffort(r, &k, d, body)
	id, err := g.reserve(r.Context(), k, d, start)
	if err != nil {
		f := &admissionFailure{status: 500, message: "Gateway error: reservation failed", cause: err}
		if recordErr := g.admission.recordRejection(k, d, f); recordErr != nil {
			log.Printf("record failed cloud reservation: %T", recordErr)
		}
		reject(w, f.message, f.status)
		return err
	}
	if k.cacheMiss != nil {
		g.recordCacheMiss(r.Context(), id, k.cacheMiss)
	}
	t := timing{}
	operation := cloudOperation(r.URL.Path, r.Method)
	batchLine := r.Context().Value(batchPriorityKey{}) != nil
	c := capture{audioDuration: operation == "audio/transcriptions" || operation == "audio/translations"}
	switch operation {
	case "responses", "embeddings", "messages", "chat/completions", "completions":
		c.tokenOperation = true
	}
	failure := ""
	var finishRelay func()
	defer func() {
		if finishRelay != nil {
			defer finishRelay()
		}
		if batchLine && errors.Is(r.Context().Err(), context.DeadlineExceeded) {
			failure = batchLineTimeoutMessage
		}
		if err := g.settle(id, t, c, failure); err != nil {
			log.Printf("settle cloud request %d: %T", id, err)
		}
	}()
	upstream := context.WithoutCancel(r.Context())
	if batchLine {
		// Queued lines have no downstream HTTP client to drain after their
		// execution deadline. Cancel even an unsolicited SSE response.
		upstream = r.Context()
	}
	ctx, cancel := context.WithCancelCause(upstream)
	defer cancel(nil)
	client, detach := context.WithCancel(r.Context())
	defer detach()
	var drainable, drainComplete atomic.Bool
	drainable.Store(requestedStream)
	done := make(chan struct{})
	stop := context.AfterFunc(client, func() {
		if !drainable.Load() {
			cancel(clientGone)
			return
		}
		if drainComplete.Load() {
			cancel(usageDrained)
			return
		}
		timer := time.NewTimer(g.drainTimeout)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel(drainElapsed)
		case <-done:
		}
	})
	defer func() { close(done); stop() }()
	req, err := http.NewRequestWithContext(ctx, r.Method, d.target, bytes.NewReader(body))
	if err != nil {
		failure = "invalid upstream request"
		reject(w, failure, 500)
		return err
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	} else if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if d.transcriptFormat != "" {
		req.Header.Set("Accept", "application/json")
	}
	if d.headerName != "" {
		req.Header.Set(d.headerName, d.headerValue)
	}
	for name, values := range d.extraHeaders {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	t.call = time.Now()
	res, denied, err := g.sendSelected(client, req, selected, &c)
	if denied != nil {
		t.end = time.Now()
		failure = denied.message
		reject(w, failure, denied.status)
		return nil
	}
	if err != nil {
		if outcome, ok := transportOutcome(ctx, err); ok {
			g.cloudHealth.record(d.provider, d.providerName, outcome, true, time.Now())
		}
		t.end = time.Now()
		failure = "upstream unavailable"
		if cause := context.Cause(ctx); cause != nil && (errors.Is(cause, clientGone) || errors.Is(cause, drainElapsed)) {
			// The downstream client ended the request first, so the provider
			// call was cancelled rather than failed. The drain cause also
			// follows a disconnect: it waits out a silent provider stream
			// before giving up.
			failure = "client disconnected before provider response"
			log.Printf("cloud forward failed (provider %d, %s): %v after %s", d.provider, operation, cause, t.end.Sub(t.call).Round(time.Millisecond))
		} else {
			log.Printf("cloud forward failed (provider %d, %s): %s (%T)", d.provider, operation, transportErrorClass(err), err)
		}
		reject(w, failure, http.StatusInternalServerError)
		return relayLogged{err}
	}
	defer res.Body.Close()
	t.end = time.Now()
	ct := strings.ToLower(res.Header.Get("Content-Type"))
	isSSE := strings.Contains(ct, "text/event-stream")
	ok := res.StatusCode >= 200 && res.StatusCode < 400
	drainable.Store(ok && isSSE)
	if client.Err() != nil && !drainable.Load() {
		cancel(clientGone)
	}
	rd := readUpstream(ctx, res.Body)
	// Deferred so that the outcome reflects the relayed body, also when the
	// relay aborts the response below.
	defer func() {
		if outcome, ok := responseOutcome(ctx, res.StatusCode, rd); ok {
			g.cloudHealth.record(d.provider, d.providerName, outcome, true, time.Now())
		}
	}()
	copyHeaders(w.Header(), res.Header)
	g.relayStarted()
	finishRelay = sync.OnceFunc(g.relayFinished)
	stopOccupancy := context.AfterFunc(client, finishRelay)
	defer stopOccupancy()
	if ok {
		c.meter = d.meter
	}
	if ok && !isSSE && d.transcriptFormat != "" {
		raw, readErr := io.ReadAll(io.LimitReader(rd, limit+1))
		t.first, t.end = rd.first, rd.last
		if readErr != nil || len(raw) > limit {
			failure = "Could not read verbose transcription response"
			reject(w, failure, http.StatusBadGateway)
			return errors.New(failure)
		}
		rendered, media, renderErr := billingcounts.RenderTranscript(raw, d.transcriptFormat)
		if renderErr != nil {
			failure = "Invalid verbose transcription response"
			reject(w, failure, http.StatusBadGateway)
			return errors.New(failure)
		}
		g.observe(ctx, d, &c, raw, &t, rd.first)
		if k.level == "FULL" && len(raw) <= jsonCaptureLimit {
			c.responseBody = raw
		}
		w.Header().Set("Content-Type", media)
		w.Header().Del("ETag")
		w.WriteHeader(res.StatusCode)
		if _, err := w.Write(rendered); err != nil {
			failure = "client transfer failed"
			return err
		}
		return nil
	}
	w.WriteHeader(res.StatusCode)
	if ok && d.images != nil {
		c.image = d.images.observe(object{})
		if c.image == nil {
			c.image = &imageUsage{model: d.images.toolModel, main: usage{}, tool: usage{}}
		}
		c.counts = c.image.main
	}
	if !ok {
		d.images = nil
		failure = fmt.Sprintf("Upstream HTTP %d", res.StatusCode)
	}
	switch {
	case isSSE:
		dst := streamWriter{w: w, client: client, onDisconnect: detach, drainComplete: &drainComplete}
		err = g.stream(ctx, d, rd, &dst, &c, &t)
		if ok && client.Err() != nil && c.providerError == "" {
			timedOut := errors.Is(context.Cause(ctx), drainElapsed)
			switch {
			case timedOut || errors.Is(context.Cause(ctx), usageDrained) || err == nil:
				if !timedOut && rd.first.IsZero() {
					failure = "Provider delivered no response body"
				} else if !batchLine {
					c.estimate(k.input)
				}
				err = nil
			}
		}
	case strings.Contains(ct, "application/json") || strings.Contains(ct, "+json"):
		err = g.relayJSON(ctx, w, d, rd, &c, &t, k.level == "FULL")
	default:
		err = g.relayOpaque(ctx, w, d, rd, &c, &t, k.level == "FULL")
	}
	if at := rd.latest.Load(); at != nil {
		t.end = *at
	}
	if t.first.IsZero() {
		t.first = rd.first
	}
	if c.providerError != "" {
		failure = c.providerError
	}
	if err != nil {
		if c.providerError == "" {
			failure = "upstream or client transfer failed"
		}
		// Headers have already been committed. Aborting the HTTP stream lets the
		// client detect a truncated body. Deferred settlement still records the failure.
		log.Printf("incomplete cloud response (provider %d): %T", d.provider, err)
		panic(http.ErrAbortHandler)
	}
	return nil
}

func (g *Gateway) relayJSON(ctx context.Context, w http.ResponseWriter, d deployment, rd *upstreamReader, c *capture, t *timing, retain bool) error {
	captureLimit := int64(jsonCaptureLimit)
	if translated(d.dialect) {
		captureLimit = limit
	}
	body, readErr := io.ReadAll(io.LimitReader(rd, captureLimit+1))
	if translated(d.dialect) && int64(len(body)) > captureLimit {
		return errors.New("provider dialect response exceeds request-size limit")
	}
	withinLimit := len(body) <= jsonCaptureLimit
	if withinLimit || translated(d.dialect) {
		body = g.observe(ctx, d, c, body, t, rd.first)
		body = translatedBody(d, body)
		if retain && len(body) > 0 && len(body) <= jsonCaptureLimit {
			c.responseBody = body
		}
	}
	if !withinLimit && d.images != nil {
		if readErr != nil {
			return readErr
		}
		return g.relayImages(ctx, d, c, t, rd, io.MultiReader(bytes.NewReader(body), rd), w, nil)
	}
	if len(body) > 0 {
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	if readErr != nil {
		return readErr
	}
	if !withinLimit && !translated(d.dialect) {
		projection := new(billingJSONProjection)
		_, _ = projection.Write(body)
		if _, err := io.Copy(io.MultiWriter(w, projection), rd); err != nil {
			return err
		}
		if projected := projection.projected(); len(projected) > 0 {
			// The response is already on the wire. Skip price enrichment and
			// let settlement price the reported usage or apply its usual fallback.
			new(Gateway).observe(ctx, d, c, projected, t, rd.first)
		}
	}
	return nil
}

func (g *Gateway) relayOpaque(ctx context.Context, w http.ResponseWriter, d deployment, rd *upstreamReader, c *capture, t *timing, retain bool) error {
	var captured bytes.Buffer
	overflow := false
	buf := make([]byte, chunkBytes)
	for {
		n, err := rd.Read(buf)
		if n > 0 {
			if !overflow {
				if captured.Len()+n > jsonCaptureLimit {
					overflow = true
					captured = bytes.Buffer{}
				} else {
					captured.Write(buf[:n])
				}
			}
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return writeErr
			}
			if len(rd.chunks) == 0 {
				if flushErr := http.NewResponseController(w).Flush(); flushErr != nil {
					return flushErr
				}
			}
		}
		if err != nil {
			if !overflow && captured.Len() > 0 {
				enriched := g.observe(ctx, d, c, captured.Bytes(), t, rd.first)
				if retain {
					c.responseBody = enriched
				}
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}
