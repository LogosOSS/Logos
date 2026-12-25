package inference

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

func TestSupportsKeepalive(t *testing.T) {
	for _, tc := range []struct {
		path, requested, model string
		want                   bool
	}{
		{"v1/chat/completions", "alias", "fixture", true},
		{"v1/completions", "fixture", "fixture", true},
		{protocols.Messages, "fixture", "fixture", true},
		{protocols.Responses, "fixture", "fixture", true},
		{"v1/audio/transcriptions", "fixture", "fixture", false},
		{"v1/audio/speech", "fixture", "fixture", false},
		{"v1/chat/completions", "", "fixture", false},
		{protocols.Messages, "WHISPER", "fixture", false},
		{protocols.Messages, "alias", "Whisper", false},
	} {
		if got := supportsKeepalive(tc.path, tc.requested, tc.model); got != tc.want {
			t.Errorf("%+v: got %t", tc, got)
		}
	}
}

func TestKeepaliveBeforeFirstToken(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.05")
	synctest.Test(t, func(t *testing.T) {
		rec := httptest.NewRecorder()
		w, _ := startKeepalive(rec, httptest.NewRequest("POST", "/", nil), "v1/chat/completions", "req")
		defer w.close()
		time.Sleep(110 * time.Millisecond)
		synctest.Wait()
		if !rec.Flushed || rec.Body.String() != strings.Repeat(keepaliveComment, 2) || rec.Header().Get("X-Request-ID") != "req" || rec.Header().Get("Content-Type") != "text/event-stream" {
			t.Fatalf("headers %v, keepalives %q", rec.Header(), rec.Body)
		}
		w.Header().Set("X-Logos-ETTFT-Ms", "123")
		w.Header().Set("X-Logos-Warmth-State", "1")
		w.WriteHeader(200)
		const data = "data: {\"choices\":[]}\n\ndata: [DONE]\n\n"
		if n, err := w.Write([]byte(data)); err != nil || n != len(data) {
			t.Fatal(n, err)
		}
		if got := rec.Body.String(); got != strings.Repeat(keepaliveComment, 2)+": logos-schedule x-logos-ettft-ms=123 x-logos-warmth-state=1\n\n"+data {
			t.Fatalf("stream %q", got)
		}
	})
}

func TestKeepaliveAtEventBoundaries(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "")
	for _, end := range []string{"\n\n", "\r\n\r\n"} {
		synctest.Test(t, func(t *testing.T) {
			rec := httptest.NewRecorder()
			w, _ := startKeepalive(rec, httptest.NewRequest("POST", "/", nil), protocols.Messages, "req")
			defer w.close()
			w.Header().Set("X-Logos-ETTFT-Ms", "123")
			w.WriteHeader(200)
			start := "data: {\"choices\":"
			rest := "[]}" + end
			w.Write([]byte(start))
			time.Sleep(16 * time.Second)
			synctest.Wait()
			if rec.Body.String() != start {
				t.Fatalf("split event %q", rec.Body)
			}
			for _, b := range []byte(rest) {
				w.Write([]byte{b})
			}
			time.Sleep(32 * time.Second)
			synctest.Wait()
			if rec.Header().Get("X-Logos-ETTFT-Ms") != "123" || rec.Body.String() != start+rest+strings.Repeat(keepaliveComment, 2) {
				t.Fatalf("headers %v, body %q", rec.Header(), rec.Body)
			}
		})
	}
}

func TestKeepaliveErrors(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.1")
	for _, tc := range []struct {
		path  string
		late  bool
		frame string
	}{
		{protocols.Messages, false, ""},
		{protocols.Messages, true, "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"busy\",\"type\":\"rate_limit_error\"}}\n\n"},
		{"v1/chat/completions", true, "data: {\"error\":{\"message\":\"busy\",\"type\":\"rate_limit_error\"}}\n\ndata: [DONE]\n\n"},
	} {
		synctest.Test(t, func(t *testing.T) {
			rec := httptest.NewRecorder()
			w, _ := startKeepalive(rec, httptest.NewRequest("POST", "/", nil), tc.path, "req")
			defer w.close()
			if tc.late {
				time.Sleep(110 * time.Millisecond)
				synctest.Wait()
			}
			w.Header().Set("Retry-After", "60")
			identity.PublicError(w, http.StatusTooManyRequests, "busy")
			if tc.late {
				if rec.Code != 200 || rec.Body.String() != keepaliveComment+tc.frame {
					t.Errorf("%s: late error %d %q", tc.path, rec.Code, rec.Body)
				}
			} else if rec.Code != 429 || rec.Header().Get("Retry-After") != "60" || !strings.Contains(rec.Body.String(), "busy") {
				t.Errorf("fast failure %d %v %q", rec.Code, rec.Header(), rec.Body)
			}
		})
	}
}

type brokenStream struct{ *httptest.ResponseRecorder }

func (b brokenStream) FlushError() error { return errors.New("client left") }

func TestKeepaliveDisconnectCancelsWork(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.1")
	synctest.Test(t, func(t *testing.T) {
		rec := httptest.NewRecorder()
		w, r := startKeepalive(brokenStream{rec}, httptest.NewRequest("POST", "/", nil), protocols.Messages, "req")
		defer w.close()
		time.Sleep(time.Second)
		synctest.Wait()
		if r.Context().Err() != context.Canceled || rec.Body.String() != keepaliveComment {
			t.Fatalf("context %v, body %q", r.Context().Err(), rec.Body)
		}
	})
}

func TestKeepaliveFlushedThroughProxy(t *testing.T) {
	t.Setenv("LOGOS_STREAM_KEEPALIVE_S", "0.02")
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stream, pending := startKeepalive(w, r, "v1/chat/completions", "fixture")
		defer stream.close()
		select {
		case <-pending.Context().Done():
			return
		case <-release:
			identity.PublicError(stream, 503, "no lane")
		}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	edge := httptest.NewServer(proxy)
	defer edge.Close()
	client := edge.Client()
	client.Timeout = 3 * time.Second
	res, err := client.Get(edge.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	first := make([]byte, len(keepaliveComment))
	if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != keepaliveComment {
		t.Fatalf("first bytes %q: %v", first, err)
	}
	close(release)
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 || res.Header.Get("X-Request-ID") != "fixture" || !strings.Contains(string(raw), "no lane") || !strings.HasSuffix(string(raw), "data: [DONE]\n\n") {
		t.Fatalf("HTTP %d, headers %v, body %q: %v", res.StatusCode, res.Header, raw, err)
	}
}
