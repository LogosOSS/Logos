package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"logos.local/gateway/modelnames"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/worker"
)

type fault struct {
	code int
	text string
}

func (f *fault) Error() string { return f.text }

type deployment struct {
	model, provider     int64
	name, kind, privacy string
	aliases             []string
	cost                int
	priority            worker.QueuePriority
}

func (d deployment) ModelNames() (string, []string) { return d.name, d.aliases }

type scope struct {
	model    int64
	required map[int64]bool
}

func handoff(h http.Header) (*scope, *fault) {
	values := h.Values("X-Logos-Gateway-Local-Deployment")
	if len(values) == 0 {
		return nil, nil
	}
	invalid := &fault{400, "Invalid local deployment selection"}
	if len(values) != 1 {
		return nil, invalid
	}
	model, rest, sep := strings.Cut(values[0], "/")
	if !sep {
		return nil, invalid
	}
	parse := func(x string) (int64, bool) {
		if len(x) == 0 || len(x) > 10 {
			return 0, false
		}
		for _, r := range x {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
		i, e := strconv.ParseInt(x, 10, 64)
		return i, e == nil
	}
	m, ok := parse(model)
	if !ok {
		return nil, invalid
	}
	ids := []string{rest}
	if strings.HasPrefix(rest, "~") {
		ids = strings.Split(rest[1:], ",")
	}
	selected := &scope{model: m, required: map[int64]bool{}}
	for _, raw := range ids {
		id, ok := parse(raw)
		if !ok {
			return nil, invalid
		}
		selected.required[id] = true
	}
	return selected, nil
}

type policy struct {
	priority int
	privacy  string
	cost     int
}

var privacyLevels = []string{"LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_IN_EU_BY_US_PROVIDER", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "THIRD_PARTY_HARDWARE"}

func resolvePolicy(ctx context.Context, db *sql.DB, h http.Header, c identity.Caller) (policy, *fault) {
	p := policy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", cost: -1024}
	vals := h.Values("Policy")
	if len(vals) == 0 {
		return p, nil
	}
	id, e := strconv.ParseInt(strings.TrimSpace(vals[0]), 10, 64)
	if e != nil || len(vals) != 1 {
		return p, &fault{400, "policy header must be an integer"}
	}
	e = db.QueryRowContext(ctx, `SELECT coalesce(p.threshold_privacy::text,'LOCAL'),coalesce(p.threshold_cost,0),coalesce(p.priority,0) FROM policies p JOIN api_keys k ON k.id=$1 LEFT JOIN users u ON u.id=k.user_id
 WHERE p.id=$2 AND k.is_active AND k.internal_service IS NULL AND (p.api_key_id=k.id OR p.team_id=k.team_id OR u.role='logos_admin')`, c.ID, id).Scan(&p.privacy, &p.cost, &p.priority)
	if errors.Is(e, sql.ErrNoRows) {
		return p, &fault{404, "Policy not found for this process"}
	}
	if e != nil {
		return p, &fault{503, "Policy lookup unavailable"}
	}
	return p, nil
}
func (p policy) queuePriority(c identity.Caller) worker.QueuePriority {
	priority := c.Priority
	if priority == 0 {
		priority = c.TeamPriority
	}
	if priority == 0 {
		priority = p.priority
	}
	if priority == 0 {
		priority = 5
	}
	role := 0
	switch {
	case c.Kind == "application":
		role = 2
	case c.Role == "app_admin" || c.Role == "logos_admin":
		role = 1
	}
	return worker.QueuePriority{Value: priority, Role: role}
}

func (p policy) allows(d deployment) bool {
	threshold := max(0, slices.Index(privacyLevels, p.privacy))
	rank := slices.Index(privacyLevels, d.privacy)
	return rank >= 0 && rank <= threshold && (p.cost == 1024 || p.cost == -1024 || d.cost >= p.cost)
}

const candidatesSQL = identity.EffectiveDeploymentsSQL + `SELECT m.id,m.name,p.id,p.provider_type::text,region.privacy_level::text,coalesce(m.weight_cost,0),
 coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'::json)
 FROM effective_deployments g JOIN models m ON m.id=g.model_id JOIN providers p ON p.id=g.provider_id
 JOIN provider_processing_privacy region ON region.provider_id=p.id
 WHERE NOT EXISTS(SELECT FROM nightly_benchmarks n WHERE n.recovery->>'provider_id'=p.id::text
 AND (coalesce(n.recovery->>'model_scoped','false')<>'true' OR n.recovery->>'model'=m.name))
 AND NOT EXISTS(SELECT FROM maintenance_calibration c WHERE c.provider_id=p.id)
 AND NOT EXISTS(SELECT FROM maintenance_benchmark b LEFT JOIN jobs j ON j.id=b.job_id WHERE b.provider_id=p.id
 AND coalesce(nullif(j.request_payload->>'model',''),m.name)=m.name) ORDER BY m.id,p.id`

func localChoices(ctx context.Context, db *sql.DB, c identity.Caller, h http.Header, model string) ([]deployment, *fault) {
	pin, bad := handoff(h)
	if bad != nil {
		return nil, bad
	}
	p, bad := resolvePolicy(ctx, db, h, c)
	if bad != nil {
		return nil, bad
	}
	rows, err := db.QueryContext(ctx, candidatesSQL, c.ID)
	if err != nil {
		return nil, &fault{503, "Deployment catalog unavailable"}
	}
	defer rows.Close()
	var all []deployment
	for rows.Next() {
		var d deployment
		var raw []byte
		if err := rows.Scan(&d.model, &d.name, &d.provider, &d.kind, &d.privacy, &d.cost, &raw); err != nil {
			return nil, &fault{503, "Deployment catalog unavailable"}
		}
		if err := json.Unmarshal(raw, &d.aliases); err != nil {
			return nil, &fault{503, "Deployment catalog unavailable"}
		}
		all = append(all, d)
	}
	if rows.Err() != nil {
		return nil, &fault{503, "Deployment catalog unavailable"}
	}
	var eligible []deployment
	for _, d := range modelnames.Resolve(all, model) {
		if pin != nil && (pin.model != d.model || !pin.required[d.provider]) {
			continue
		}
		if !p.allows(d) {
			continue
		}
		if d.kind == "cloud" && pin == nil {
			return nil, &fault{503, "Cloud routing is unavailable on this orchestrator"}
		}
		if d.kind == "logosnode" {
			d.priority = p.queuePriority(c)
			eligible = append(eligible, d)
		}
	}
	if len(eligible) == 0 {
		if pin != nil {
			return nil, &fault{404, "Selected local deployment is no longer available for this key"}
		}
		return nil, &fault{404, "No permitted deployment for this model"}
	}
	return eligible, nil
}
