package inference

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/systemone"
)

type decisionAdapterKey struct{}

func laneModel(ctx context.Context, selected string) string {
	if useAdapter, _ := ctx.Value(decisionAdapterKey{}).(bool); useAdapter {
		return systemone.Adapter()
	}
	return selected
}

type decisionReply struct {
	body     bytes.Buffer
	header   http.Header
	code     int
	overflow bool
}

func (d *decisionReply) Header() http.Header { return d.header }
func (d *decisionReply) WriteHeader(status int) {
	if d.code == 0 {
		d.code = status
	}
}
func (d *decisionReply) Write(p []byte) (int, error) {
	d.WriteHeader(200)
	if len(p) > 1<<20-d.body.Len() {
		d.overflow = true
		return 0, errors.New("decision completion exceeds limit")
	}
	return d.body.Write(p)
}

func (a *API) answerDecision(w http.ResponseWriter, r *http.Request, raw []byte, model string) bool {
	if r.URL.Path != "/v1/systemone" || !systemone.Recognizes(model) {
		return false
	}
	answer, failure := systemone.Answer(r.Context(), model, raw, func(ctx context.Context, payload map[string]any) (int, json.RawMessage) {
		body, err := json.Marshal(payload)
		if err != nil {
			return 502, nil
		}
		q := r.Clone(context.WithValue(ctx, decisionAdapterKey{}, true))
		q.URL.Path = "/v1/completions"
		q.URL.RawPath = ""
		q.RequestURI = q.URL.RequestURI()
		q.Body = io.NopCloser(bytes.NewReader(body))
		q.ContentLength = int64(len(body))
		q.GetBody = nil
		q.Header.Del("Content-Length")
		q.Header.Set("Content-Type", "application/json")
		reply := &decisionReply{header: make(http.Header)}
		if key, ok := a.Auth.Authenticate(reply, q); ok {
			a.execute(reply, q, "v1/completions", key, time.Now(), false)
		}
		if reply.overflow || !json.Valid(reply.body.Bytes()) {
			return 502, []byte(`{"error":{"message":"The model returned an unreadable response."}}`)
		}
		return reply.code, reply.body.Bytes()
	})
	if r.Context().Err() != nil {
		w.WriteHeader(499)
		return true
	}
	if failure != nil {
		if failure.Body == nil {
			identity.PublicError(w, failure.Status, failure.Message)
		} else {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(failure.Status)
			_ = json.NewEncoder(w).Encode(failure.Body)
		}
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
	return true
}
