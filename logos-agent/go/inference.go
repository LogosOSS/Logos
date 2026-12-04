package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"logos.local/agent/capacity"
)

var dnsLabel = regexp.MustCompile("^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$")

func validProviderURL(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, "\\?#") || strings.ContainsFunc(raw, func(r rune) bool { return r < 33 }) {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || strings.HasSuffix(u.Host, ":") || !slices.Contains([]string{"", "/", "/v1", "/v1/"}, u.EscapedPath()) {
		return false
	}
	if port := u.Port(); port != "" {
		p, err := strconv.Atoi(port)
		if err != nil || p < 1 || p > 65535 {
			return false
		}
	}
	host := u.Hostname()
	if strings.Contains(host, "%") {
		return false
	}
	if strings.Contains(host, ":") {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is6() && strings.HasPrefix(u.Host, "[")
	}
	if strings.Trim(host, ".0123456789") == "" {
		ip, err := netip.ParseAddr(host)
		return err == nil && ip.Is4()
	}
	if strings.ContainsAny(u.Host, "[]") {
		return false
	}
	labels := strings.Split(strings.TrimSuffix(host, "."), ".")
	for _, label := range labels {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	if len(labels) > 1 {
		c := labels[len(labels)-1][0]
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
	}
	return true
}
func remoteConfigured() bool {
	network := os.Getenv("LOGOS_AGENT_REMOTE_NETWORK")
	if _, set := os.LookupEnv("LOGOS_AGENT_REMOTE_NETWORK"); !set {
		network = "logos-agent-remote-net"
	}
	return !slices.Contains([]string{"", "bridge", "host", "none", setting("LOGOS_AGENT_SESSION_NETWORK", "logos-agent-net"), setting("LOGOS_AGENT_SESSION_EGRESS_NETWORK", "logos-agent-egress-net")}, network)
}

// Only the registry and its approved provider protocol determine the
// destination. The Core does not read a credential into process memory.
const cloudCatalogSQL = `SELECT p.id,p.name,m.id,m.name,p.base_url FROM model_provider mp
 JOIN models m ON m.id=mp.model_id JOIN providers p ON p.id=mp.provider_id
 CROSS JOIN LATERAL (SELECT coalesce(nullif(mp.api_key,''),p.api_key,'') AS raw_key) credential
 WHERE p.provider_type='cloud' AND p.cloud_provider_type='logos'
 AND length(credential.raw_key) BETWEEN 1 AND 512 AND credential.raw_key ~ '^[A-Za-z0-9._~+/=-]+$'
 AND ((coalesce(btrim(p.auth_name),'')='' AND coalesce(p.auth_format,'')='') OR
 (lower(coalesce(btrim(p.auth_name),'')) IN ('','authorization') AND p.auth_format='Bearer {}'))`

type cloudChoice struct {
	ProviderID   int    `json:"provider_id"`
	ProviderName string `json:"provider_name"`
	ModelID      int    `json:"model_id"`
	Model        string `json:"model"`
	base         string
}
type selection struct {
	present    bool
	Mode       string  `json:"mode"`
	Model      *string `json:"model"`
	ProviderID *int    `json:"provider_id"`
	ModelID    *int    `json:"model_id"`
	base       *string
}

func (s selection) matches(c cloudChoice) bool {
	return s.ProviderID != nil && *s.ProviderID == c.ProviderID && s.ModelID != nil && *s.ModelID == c.ModelID && s.Model != nil && *s.Model == c.Model && s.base != nil && *s.base == c.base
}

type localPolicy struct {
	Offered  []string `json:"models"`
	Default  string   `json:"default"`
	OK       bool     `json:"local_only"`
	Detail   string   `json:"detail"`
	names    map[string]string
	lane     map[capacity.Deployment]bool
	identity string
}

func (d database) localModels(ctx context.Context) localPolicy {
	policy := localPolicy{Offered: []string{}, names: map[string]string{}, lane: map[capacity.Deployment]bool{}}
	if os.Getenv("LOGOS_INTERNAL_SECRET") == "" {
		policy.Detail = "LOGOS_INTERNAL_SECRET is not configured"
		return policy
	}
	key, err := d.workerRead(ctx, "", "agent_key_id", nil)
	if err != nil {
		policy.Detail = "model permissions unreadable"
		return policy
	}
	if string(key) == "null" {
		policy.Detail = "Internal agent identity is missing or disabled; check database migrations"
		return policy
	}
	policy.identity = string(key)
	raw, err := d.workerRead(ctx, "", "reachable_deployments", nil)
	var rows []struct {
		Name     string      `json:"model_name"`
		Provider json.Number `json:"provider_id"`
		Model    json.Number `json:"model_id"`
		Aliases  *string     `json:"aliases"`
	}
	if err != nil || json.Unmarshal(raw, &rows) != nil {
		policy.Detail = "model permissions unreadable"
		return policy
	}
	primary := map[string]bool{}
	for _, r := range rows {
		name := strings.TrimSpace(r.Name)
		if name == "" {
			continue
		}
		if r.Provider != "" && r.Model != "" {
			policy.lane[capacity.Deployment{Provider: r.Provider.String(), Model: r.Model.String()}] = true
		}
		lower := strings.ToLower(name)
		if !primary[lower] {
			primary[lower] = true
			policy.Offered = append(policy.Offered, name)
		}
		names := []string{lower}
		if r.Aliases != nil {
			names = append(names, strings.Split(*r.Aliases, ",")...)
		}
		for _, key := range names {
			k := strings.ToLower(strings.TrimSpace(key))
			if k != "" && policy.names[k] == "" {
				policy.names[k] = name
			}
		}
	}
	slices.Sort(policy.Offered)
	if len(policy.Offered) == 0 {
		policy.Detail = "the agent key reaches no locally served model, so there is nothing a session could be driven by"
		return policy
	}
	policy.OK = true
	policy.Detail = fmt.Sprintf("%d locally served model(s) reachable, no cloud provider", len(policy.Offered))
	if configured := strings.TrimSpace(os.Getenv("LOGOS_AGENT_DEFAULT_MODEL")); configured != "" {
		if policy.names[strings.ToLower(configured)] != "" {
			policy.Default = configured
		}
	} else if policy.names["local-most-powerful"] != "" {
		policy.Default = "local-most-powerful"
	} else if len(policy.Offered) == 1 {
		policy.Default = policy.Offered[0]
	}
	return policy
}
func (d database) cloudChoices(ctx context.Context) ([]cloudChoice, error) {
	result := []cloudChoice{}
	if !remoteConfigured() {
		return result, nil
	}
	rows, err := d.QueryContext(ctx, cloudCatalogSQL+" ORDER BY p.name,m.name,p.id,m.id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c cloudChoice
		var raw *string
		if err := rows.Scan(&c.ProviderID, &c.ProviderName, &c.ModelID, &c.Model, &raw); err != nil {
			return nil, err
		}
		if raw != nil && validProviderURL(*raw) {
			c.base = *raw
			result = append(result, c)
		}
	}
	return result, rows.Err()
}
func (d database) inferenceSelection(ctx context.Context) (selection, error) {
	return loadSelection(ctx, d)
}
func loadSelection(ctx context.Context, conn queryRow) (selection, error) {
	var s selection
	err := conn.QueryRowContext(ctx, "SELECT mode,model,provider_id,model_id,provider_base_url FROM agent_inference_settings WHERE id=1").Scan(&s.Mode, &s.Model, &s.ProviderID, &s.ModelID, &s.base)
	if errors.Is(err, sql.ErrNoRows) {
		return selection{Mode: "local"}, nil
	}
	s.present = err == nil
	return s, err
}
func (d database) saveSelection(ctx context.Context, s selection, by string) error {
	_, err := d.ExecContext(ctx, `INSERT INTO agent_inference_settings(id,mode,model,provider_id,model_id,provider_base_url,updated_by,updated_at)
	VALUES(1,$1,$2,$3,$4,$5,$6,now()) ON CONFLICT(id) DO UPDATE SET mode=excluded.mode,model=excluded.model,provider_id=excluded.provider_id,
	model_id=excluded.model_id,provider_base_url=excluded.provider_base_url,updated_by=excluded.updated_by,updated_at=excluded.updated_at`, s.Mode, s.Model, s.ProviderID, s.ModelID, s.base, by)
	return err
}

func (a *agentAPI) modelSettings(w http.ResponseWriter, r *http.Request) {
	models := r.URL.Path == "/models"
	if r.Method != "GET" && (models || r.Method != "PUT") {
		methods := "GET"
		if !models {
			methods = "GET, PUT"
		}
		w.Header().Set("Allow", methods)
		reject(w, 405, "Method Not Allowed")
		return
	}
	operator, ok := a.requireOperator(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	local := a.store.localModels(ctx)
	if models {
		respond(w, 200, local)
		return
	}
	choices, err := a.store.cloudChoices(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	if r.Method == "PUT" {
		var requested selection
		dec := json.NewDecoder(r.Body)
		if err := dec.Decode(&requested); err != nil || dec.Decode(new(any)) != io.EOF || !slices.Contains([]string{"local", "cloud"}, requested.Mode) ||
			requested.Model != nil && (*requested.Model == "" || utf8.RuneCountInString(*requested.Model) > 255) ||
			requested.ProviderID != nil && (*requested.ProviderID < 1 || *requested.ProviderID > 2147483647) ||
			requested.ModelID != nil && (*requested.ModelID < 1 || *requested.ModelID > 2147483647) {
			reject(w, 422, "Invalid inference settings")
			return
		}
		if requested.Mode == "cloud" {
			for _, c := range choices {
				if requested.ProviderID != nil && requested.ModelID != nil && *requested.ProviderID == c.ProviderID && *requested.ModelID == c.ModelID && (requested.Model == nil || *requested.Model == c.Model) {
					requested.Model = &c.Model
					requested.base = &c.base
					break
				}
			}
			if requested.base == nil {
				reject(w, 400, "Select an approved, authenticated cloud model deployment")
				return
			}
		} else {
			if requested.ProviderID != nil || requested.ModelID != nil {
				reject(w, 400, "Remote deployment IDs do not apply to a local model")
				return
			}
			if requested.Model != nil {
				canonical := local.names[strings.ToLower(strings.TrimSpace(*requested.Model))]
				if !local.OK || canonical == "" {
					reject(w, 400, "Model is not among the locally served models this runner's key may use")
					return
				}
				requested.Model = &canonical
			}
		}
		if err := a.store.saveSelection(ctx, requested, operator.name); err != nil {
			http.Error(w, "Internal Server Error", 500)
			return
		}
	}
	selected, err := a.store.inferenceSelection(ctx)
	if err != nil {
		http.Error(w, "Internal Server Error", 500)
		return
	}
	valid := selected.Mode != "cloud" || slices.ContainsFunc(choices, selected.matches)
	respond(w, 200, struct {
		selection
		Local []string      `json:"local_models"`
		Cloud []cloudChoice `json:"cloud_options"`
		Valid bool          `json:"cloud_selection_valid"`
	}{selected, local.Offered, choices, valid})
}
