package monitoring

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
)

func taggedRequest(tag string) *http.Request {
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader("{}"))
	r.Header.Set("X-Logos-Client-Tag", tag)
	return r
}

func TestCancelOnlyMatchingStreamsAndRemoveTags(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := &Live{Secret: "fixture"}
		m := http.NewServeMux()
		live.Routes(m)
		closed := make(chan string, 3)
		stream := live.Tagged(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() { closed <- r.Header.Get("X-Logos-Client-Tag") }()
			_, _ = io.WriteString(w, "data: token\n\n")
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
		}))
		for range 3 {
			go stream.ServeHTTP(httptest.NewRecorder(), taggedRequest("same"))
		}
		synctest.Wait()
		const route = "/internal/client_tags/cancel"
		const body = `{"tag":"same"}`
		if w := hit(m, "POST", route, "wrong", body); w.Code != 401 {
			t.Fatalf("invalid secret: %d", w.Code)
		}
		if w := hit(m, "POST", route, "fixture", `{"tag":"other"}`); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"cancelled":0}` {
			t.Fatal(w.Code, w.Body)
		}
		synctest.Wait()
		if len(closed) != 0 || len(live.tags["same"]) != 3 {
			t.Fatal("unrelated cancellation ended a stream")
		}
		if w := hit(m, "POST", route, "fixture", body); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"cancelled":3}` {
			t.Fatal(w.Code, w.Body)
		}
		synctest.Wait()
		if len(closed) != 3 || len(live.tags) != 0 {
			t.Fatal("tagged stream cleanup incomplete")
		}
	})
}

func TestTaggedRequestCancellationAfterReadingBody(t *testing.T) {
	live := &Live{Secret: "fixture"}
	m := http.NewServeMux()
	live.Routes(m)
	for _, action := range []string{"untagged", "cancel tag", "client left"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := taggedRequest("fixture").WithContext(ctx)
			if action == "untagged" {
				req.Header.Del("X-Logos-Client-Tag")
			}
			live.Tagged(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if r.Body != req.Body || r.Context().Err() != nil {
					t.Fatal("request altered or cancelled")
				}
				if action == "untagged" {
					if r != req || len(live.tags) != 0 {
						t.Fatal("registered untagged request")
					}
					return
				}
				if raw, err := io.ReadAll(r.Body); err != nil || string(raw) != "{}" {
					t.Fatalf("body %q: %v", raw, err)
				}
				if action == "client left" {
					cancel()
				} else {
					w := hit(m, "POST", "/internal/client_tags/cancel", "fixture", `{"tag":"fixture"}`)
					if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"cancelled":1}` {
						t.Fatal(w.Code, w.Body)
					}
				}
				for range 2 {
					if r.Context().Err() != context.Canceled {
						t.Fatal("cancellation not immediately observable")
					}
				}
			})).ServeHTTP(httptest.NewRecorder(), req)
			if len(live.tags) != 0 {
				t.Fatal("tag not released")
			}
		})
	}
}
