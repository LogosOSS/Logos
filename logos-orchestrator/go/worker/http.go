package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const nodePath = "/logosdb/providers/logosnode/"

type Identities interface {
	Provider(context.Context, string) (Admission, error)
	IsAdmin(context.Context, string) (bool, error)
}

type Postgres struct{ DB *sql.DB }

func (p Postgres) Provider(ctx context.Context, key string) (Admission, error) {
	var a Admission
	err := p.DB.QueryRowContext(ctx, "SELECT id,coalesce(name,'') FROM providers WHERE api_key=$1 AND provider_type='logosnode'", key).Scan(&a.Provider, &a.Worker)
	if err == nil && a.Worker == "" {
		a.Worker = "worker-" + strconv.FormatInt(a.Provider, 10)
	}
	return a, err
}
func (p Postgres) IsAdmin(ctx context.Context, key string) (bool, error) {
	var admin bool
	err := p.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT FROM api_keys k JOIN users u ON u.id=k.user_id
 WHERE k.key_value=$1 AND k.is_active AND k.internal_service IS NULL AND u.role='logos_admin')`, key).Scan(&admin)
	return admin, err
}

type API struct {
	LaneHolds      LaneHoldStore
	Profiles       ModelProfileStore
	ShareProfiles  bool
	NodeConfig     NodeConfigStore
	NodeSettings   NodeSettingsStore
	Registrar      Registrar
	Registry       *Registry
	Identities     Identities
	HFToken        string
	AllowInsecure  bool
	TrustedProxies []netip.Prefix
}

func (a *API) Routes(m *http.ServeMux) {
	a.maintenanceRoutes(m)
	for _, op := range []struct {
		path, action string
		timeout      time.Duration
	}{
		{"apply", "apply_lanes", 180 * time.Second}, {"sleep", "sleep_lane", 120 * time.Second}, {"wake", "wake_lane", 120 * time.Second}, {"reconfigure", "reconfigure_lane", 180 * time.Second},
	} {
		m.HandleFunc("POST "+nodePath+"lanes/"+op.path, func(w http.ResponseWriter, r *http.Request) { a.laneAction(w, r, op.action, op.timeout) })
	}
	m.HandleFunc("POST "+nodePath+"model-profiles", func(w http.ResponseWriter, r *http.Request) { a.modelProfiles(w, r, false) })
	m.HandleFunc("POST "+nodePath+"calibration-reservation", func(w http.ResponseWriter, r *http.Request) { a.modelProfiles(w, r, true) })

	m.HandleFunc("POST "+nodePath+"node-config/get", a.adminNodeConfig)
	m.HandleFunc("POST "+nodePath+"node-config", func(w http.ResponseWriter, r *http.Request) { a.nodeConfig(w, r, false) })
	m.HandleFunc("POST "+nodePath+"node-config/import", func(w http.ResponseWriter, r *http.Request) { a.nodeConfig(w, r, true) })
	m.HandleFunc("POST "+nodePath+"register", a.register)
	m.HandleFunc("POST "+nodePath+"node-settings", func(w http.ResponseWriter, r *http.Request) { a.nodeSettings(w, r, false) })
	m.HandleFunc("POST "+nodePath+"node-settings/import", func(w http.ResponseWriter, r *http.Request) { a.nodeSettings(w, r, true) })
	m.HandleFunc("POST "+nodePath+"auth", a.auth)
	m.HandleFunc("GET "+nodePath+"session", a.socket)
	for _, path := range []string{"status", "lanes", "devices"} {
		m.HandleFunc("POST "+nodePath+path, func(w http.ResponseWriter, r *http.Request) { a.status(w, r, path) })
	}
}
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *API) secure(r *http.Request, ws bool) bool {
	if a.AllowInsecure || r.TLS != nil {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")))
	if proto != "https" && !(ws && proto == "wss") {
		return false
	}
	for _, network := range a.TrustedProxies {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

func (a *API) auth(w http.ResponseWriter, r *http.Request) {
	if !a.secure(r, false) {
		writeJSON(w, 400, map[string]string{"detail": "TLS is required for logosnode auth/session endpoints"})
		return
	}
	var input struct {
		Key          *string  `json:"shared_key"`
		Capabilities []string `json:"capabilities_models"`
		Configured   []string `json:"configured_models"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&input); err != nil || input.Key == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid worker authentication request"})
		return
	}
	aData, ok := a.workerIdentity(w, r, *input.Key)
	if !ok {
		return
	}
	aData.Capabilities = input.Capabilities
	aData.Configured = input.Configured
	if r.Host == "" {
		writeJSON(w, 400, map[string]string{"detail": "Missing Host header for websocket URL generation"})
		return
	}
	token, err := a.Registry.Issue(aData)
	if err != nil {
		writeJSON(w, 409, map[string]string{"detail": err.Error()})
		return
	}
	scheme := "wss"
	if a.AllowInsecure {
		scheme = "ws"
	}
	ws := url.URL{Scheme: scheme, Host: r.Host, Path: nodePath + "session", RawQuery: url.Values{"token": {token}}.Encode()}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, map[string]any{"session_token": token, "ws_url": ws.String(), "worker_id": aData.Worker, "expires_in_seconds": 60, "hf_token": a.HFToken})
}

func (a *API) socket(w http.ResponseWriter, r *http.Request) {
	if !a.secure(r, true) {
		http.Error(w, "TLS required", 403)
		return
	}
	t, ok := a.Registry.Consume(r.URL.Query().Get("token"))
	if !ok {
		http.Error(w, "Invalid or expired token", 403)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	_ = a.Registry.Serve(r.Context(), conn, t)
}

func (a *API) requireAdmin(w http.ResponseWriter, r *http.Request, key string) bool {
	admin, err := a.Identities.IsAdmin(r.Context(), key)
	if err != nil {
		writeJSON(w, 503, map[string]string{"detail": "Provider database unavailable"})
		return false
	}
	if !admin {
		writeJSON(w, 403, map[string]string{"detail": "Logos Admin access required"})
		return false
	}
	return true
}

func (a *API) status(w http.ResponseWriter, r *http.Request, kind string) {
	var input struct {
		Key      *string `json:"logos_key"`
		Provider *int64  `json:"provider_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 50<<20)).Decode(&input); err != nil || input.Key == nil || input.Provider == nil {
		writeJSON(w, 422, map[string]string{"detail": "Invalid provider status request"})
		return
	}
	if !a.requireAdmin(w, r, *input.Key) {
		return
	}
	snap, err := a.Registry.Snapshot(*input.Provider)
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": err.Error()})
		return
	}
	switch kind {
	case "status":
		writeJSON(w, 200, snap)
	case "lanes":
		var lanes []json.RawMessage
		_ = json.Unmarshal(snap.Runtime["lanes"], &lanes)
		if lanes == nil {
			lanes = []json.RawMessage{}
		}
		writeJSON(w, 200, map[string]any{"lanes": lanes})
	case "devices":
		var d map[string]json.RawMessage
		_ = json.Unmarshal(snap.Runtime["devices"], &d)
		if d == nil {
			d = map[string]json.RawMessage{}
		}
		writeJSON(w, 200, map[string]any{"devices": d})
	}
}

func TrustedNetworks(value string) ([]netip.Prefix, error) {
	var networks []netip.Prefix
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		network, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy network %q: %w", part, err)
		}
		networks = append(networks, network)
	}
	return networks, nil
}
