// Package inferencejobs stores asynchronous local inference in the shared jobs table.
package inferencejobs

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"logos.local/orchestrator/gatewayclient"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
)

const maxBody = 50 << 20

type ownership interface {
	BatchKey(context.Context, int) (identity.Caller, error)
	Agent(context.Context, int) (identity.Caller, error)
}
type targetFunc func(*http.Request, identity.Caller, map[string]any) (string, int64, int64, bool, int, string)
type executeFunc func(http.ResponseWriter, *http.Request, identity.Caller)

type API struct {
	publicOrigin string
	uploads      uploads
	db           *sql.DB
	auth         *identity.Public
	keys         ownership
	target       targetFunc
	execute      executeFunc
	gateway      *gatewayclient.Proxy
	clientIP     func(*http.Request) string
	installation string
	wake         chan struct{}
	finished     chan int64
	active       sync.WaitGroup
}

func New(db *sql.DB, auth *identity.Public, keys ownership, target targetFunc, execute executeFunc, gateway *gatewayclient.Proxy, ip func(*http.Request) string) *API {
	var id [16]byte
	rand.Read(id[:])
	return &API{
		db: db, auth: auth, keys: keys, target: target, execute: execute, gateway: gateway, clientIP: ip,
		installation: hex.EncodeToString(id[:]), wake: make(chan struct{}, 1), finished: make(chan int64, 16),
	}
}

// SetPublicOrigin validates the operator-supplied origin used in job receipts.
// Without one, clients resolve the relative job location at their ingress.
func (a *API) SetPublicOrigin(raw string) error {
	origin := strings.TrimRight(raw, "/")
	if raw != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
			return errors.New("job public origin must be an HTTP or HTTPS origin")
		}
	}
	a.publicOrigin = origin
	return nil
}
func (a *API) Routes(m *http.ServeMux) {
	for uri, op := range protocols.LocalRoutes(true) {
		m.HandleFunc("POST "+uri, func(w http.ResponseWriter, r *http.Request) { a.submit(w, r, op) })
	}
	m.HandleFunc("GET /jobs/{id}", a.poll)
}

// The job's bearer is never persisted. Only the properties needed to revalidate
// the original execution scope are restored when a different process claims it.
type snapshot struct {
	UploadID    string            `json:"upload_id,omitempty"`
	UploadOwner string            `json:"upload_owner,omitempty"`
	Executor    string            `json:"executor"`
	Path        string            `json:"path"`
	Method      string            `json:"method"`
	Body        map[string]any    `json:"body"`
	FullBody    []byte            `json:"body_with_nul,omitempty"`
	Headers     map[string]string `json:"headers"`
	ClientIP    string            `json:"client_ip"`
	KeyID       int               `json:"api_key_id"`
	Team        *int              `json:"team_id"`
	User        *int              `json:"user_id"`
	Environment string            `json:"environment"`
	Model       string            `json:"resolved_model"`
	ProviderID  int64             `json:"provider_id,omitempty"`
	ModelID     int64             `json:"model_id,omitempty"`
	Agent       bool              `json:"agent_service,omitempty"`
}

const native = "logos-local-inference-v1"

func decodeObject(b []byte) (map[string]any, error) {
	var doc map[string]any
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if err := d.Decode(&doc); err != nil || doc == nil || d.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected a single JSON object")
	}
	return doc, nil
}

// PostgreSQL text and jsonb cannot contain a NUL codepoint. Preserve literal
// backslash-u text, which is ordinary content and survives the JSON roundtrip.
func stripNUL(value any) any {
	switch v := value.(type) {
	case string:
		return strings.ReplaceAll(v, "\x00", "")
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[strings.ReplaceAll(k, "\x00", "")] = stripNUL(item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = stripNUL(item)
		}
		return out
	default:
		return value
	}
}

func storedHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	// Preserve only the effective context name. Scope it against the
	// revalidated owner at execution, including after replica recovery.
	contexts := h.Values("Logos-Context")
	if len(contexts) == 0 {
		contexts = h.Values("Logos_context")
	}
	if len(contexts) > 0 && strings.TrimSpace(contexts[0]) != "" {
		out["logos-context"] = strings.TrimSpace(contexts[0])
	}
	for name := range h {
		n := strings.ToLower(name)
		if strings.Contains(n, "authorization") || strings.Contains(n, "cookie") || strings.Contains(n, "secret") || strings.Contains(n, "token") || strings.Contains(n, "key") {
			out[n] = "[REDACTED]"
			continue
		}
		switch n {
		case "content-type", "x-logos-workflow-tag", "logos-workflow-tag", "logos-logging", "logos_logging", "x-logos-provider", "x-logos-gateway-local-deployment", "accept", "user-agent", "anthropic-version", "anthropic-beta":
			out[n] = h.Get(name)
		}
	}
	return out
}
func agentToken(h http.Header) bool {
	for _, n := range []string{"Logos_Key", "Logos-Key", "Authorization"} {
		if v := strings.TrimSpace(h.Get(n)); v != "" {
			if n == "Authorization" && len(v) >= 7 && strings.EqualFold(v[:7], "Bearer ") {
				v = strings.TrimSpace(v[7:])
			}
			return strings.HasPrefix(v, "ac1.")
		}
	}
	return false
}
func publicJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func (a *API) signal() {
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

func (a *API) submit(w http.ResponseWriter, r *http.Request, path string) {
	if !protocols.Canonical(r) {
		identity.PublicError(w, 404, "Not found")
		return
	}
	key, ok := a.auth.Authenticate(w, r)
	if !ok {
		return
	}
	body, raw, upload, parseError := protocols.ReadBody(w, r, path)
	if parseError != nil {
		identity.PublicError(w, parseError.Code, parseError.Message)
		return
	}
	if value := body["model"]; value != nil {
		if _, ok := value.(string); !ok {
			identity.PublicError(w, 400, "model must be a string")
			return
		}
	}
	if _, ok := body["_logos_multipart"]; ok {
		identity.PublicError(w, 400, "Invalid multipart inference request")
		return
	}
	if field := protocols.StatefulReference(body); field != "" {
		identity.PublicError(w, 400, protocols.StatelessError(field))
		return
	}
	model, modelID, provider, cloud, code, _ := a.target(r, key, body)
	if code != 0 {
		// Selection errors belong to the result of an authenticated job. Its
		// local executor revalidates the submitted model and records that attempt.
		model, _ = body["model"].(string)
		modelID, provider, cloud = 0, 0, false
	}
	if cloud {
		if a.gateway == nil || model == "" || provider <= 0 || strings.HasPrefix(strings.ToLower(model), "logos-v") {
			identity.PublicError(w, 503, "Cloud routing unavailable")
			return
		}
		q := r.Clone(r.Context())
		q.Header.Set("X-Logos-Provider", strconv.FormatInt(provider, 10))
		if err := protocols.ForwardBody(q, body, upload, model, true); err != nil {
			identity.PublicError(w, 400, "Invalid inference request")
			return
		}
		a.gateway.ServeHTTP(w, q)
		return
	}
	doc := snapshot{
		Executor: native, Path: path, Method: http.MethodPost, Body: body, Headers: storedHeaders(r.Header),
		KeyID: key.ID, Team: key.Team, User: key.User, Environment: key.Environment, Agent: agentToken(r.Header),
		Model: model, ModelID: modelID, ProviderID: provider,
	}
	if a.clientIP != nil {
		doc.ClientIP = a.clientIP(r)
	}
	if upload != nil {
		token, ok := a.uploads.hold(upload, cap(a.finished))
		if !ok {
			identity.PublicError(w, 503, "Local audio job capacity reached")
			return
		}
		doc.UploadID, doc.UploadOwner = token, a.installation
		doc.Body = stripNUL(upload.Audit()).(map[string]any)
	} else if bytes.Contains(raw, []byte(`\u0000`)) {
		doc.Body = stripNUL(body).(map[string]any)
		doc.FullBody = raw
	}
	encoded, err := json.Marshal(doc)
	if err != nil {
		if doc.UploadID != "" {
			a.uploads.take(doc.UploadID)
		}
		identity.PublicError(w, 400, "Invalid inference request")
		return
	}
	var id int64
	err = a.db.QueryRowContext(r.Context(), `INSERT INTO jobs(status,request_payload,api_key_id,team_id,user_id,environment)
 VALUES('pending',$1::jsonb,$2,$3,$4,$5) RETURNING id`, string(encoded), key.ID, key.Team, key.User, key.Environment).Scan(&id)
	if err != nil {
		if doc.UploadID != "" {
			a.uploads.take(doc.UploadID)
		}
		identity.PublicError(w, 503, "Could not create job")
		return
	}
	if doc.UploadID != "" {
		a.uploads.bind(doc.UploadID, id)
	}
	a.signal()
	location := a.publicOrigin + fmt.Sprintf("/jobs/%d", id)
	w.Header().Set("Location", location)
	publicJSON(w, http.StatusAccepted, map[string]any{"job_id": id, "team_id": key.Team, "status_url": location})
}
