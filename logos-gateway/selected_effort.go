package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strings"

	"logos.local/gateway/credentials"
	"logos.local/gateway/effort"
)

type effortTarget struct {
	provider int
	model    int
}

type selectedEffort struct {
	target  effortTarget
	payload document
}

// Only the orchestrator's return trip opted into adaptation. In particular,
// named cloud calls do not inherit a scale learned on an automatic route.
func (g *Gateway) prepareSelectedEffort(r *http.Request, k *gatewayKey, d deployment, body []byte) (*selectedEffort, []byte) {
	if k.reasoningEffort == "" && d.dialect != fromResponses && d.dialect != fromChat {
		return nil, body
	}
	tags := r.Header.Values(credentials.SelectionHeader)
	if len(tags) != 1 || !credentials.Selected(tags[0], k.id, d.name, os.Getenv("LOGOS_INTERNAL_SECRET")) {
		return nil, body
	}
	switch cloudOperation(r.URL.Path, r.Method) {
	case "chat/completions", "completions", "responses", "messages":
	default:
		return nil, body
	}
	// Apply to the actual provider dialect, retaining exact JSON numbers. The
	// original request stays in k.input for logging and disconnect estimates.
	a := &selectedEffort{effortTarget{d.provider, d.model}, decodeDoc(body)}
	scale := g.effortScales.Load(a.target)
	value, changed := scale.Apply(a.payload)
	if value == "" {
		return nil, body
	}
	if changed {
		adapted, err := json.Marshal(a.payload)
		if err != nil {
			return nil, body
		}
		body = adapted
	}
	k.reasoningEffort = value
	return a, body
}

// sendSelected shares the initial reservation, stream deadline and final
// settlement. A second attempt is allowed only before exposing any response.
func (g *Gateway) sendSelected(client context.Context, req *http.Request, a *selectedEffort, c *capture) (*http.Response, *admissionFailure, error) {
	res, err := g.client.Do(req)
	if err != nil || a == nil || client.Err() != nil {
		return res, nil, err
	}
	scale := providerEffortRejection(res)
	if len(scale) == 0 {
		return res, nil, nil
	}
	g.effortScales.Learn(a.target, scale)
	value, changed := scale.Apply(a.payload)
	if !changed || client.Err() != nil {
		return res, nil, nil
	}
	body, err := json.Marshal(a.payload)
	if err != nil {
		return res, nil, nil
	}
	retry := req.Clone(req.Context())
	retry.Body = io.NopCloser(bytes.NewReader(body))
	retry.ContentLength = int64(len(body))
	retry.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	res.Body.Close()
	if denied := g.admission.checkProviderCap(client, a.target.provider); denied != nil {
		return nil, denied, nil
	}
	if err := client.Err(); err != nil {
		return nil, nil, err
	}
	c.resentEffort = value
	res, err = g.client.Do(retry)
	return res, nil, err
}

type readFailure struct{ err error }

func (f readFailure) Read([]byte) (int, error) { return 0, f.err }

// Restore the prefix and any terminal read failure for the regular relay when
// the error was unrelated, incomplete, already metered, or too large to inspect.
func providerEffortRejection(res *http.Response) effort.Scale {
	const maxError = 64 << 10
	// Only validation errors and template failures can reject a level.
	switch res.StatusCode {
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusInternalServerError:
	default:
		return nil
	}
	if res.ContentLength > maxError || strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "text/event-stream") {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxError+1))
	var tail io.Reader = res.Body
	if err != nil {
		tail = readFailure{err}
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), tail), res.Body}
	if err != nil || len(body) > maxError {
		return nil
	}

	return validationScale(parseObject(body))
}

func validationScale(fields object) effort.Scale {
	for _, key := range []string{"usage", "usageMetadata", "response", "tool_usage", "output", "data", "choices"} {
		if len(fields[key]) > 0 {
			return nil
		}
	}
	detail := parseObject(fields["error"])
	if detail == nil {
		detail = fields
	}
	switch jsonText(detail["param"]) {
	case "", "effort", "reasoning_effort", "reasoning.effort", "output_config.effort", "chat_template_kwargs.reasoning_effort":
		return effort.Rejection([]byte(jsonText(detail["message"])))
	}
	return nil
}
