package inference

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"logos.local/gateway/modelnames"
	"logos.local/orchestrator/classification"
	"logos.local/orchestrator/identity"
	"logos.local/orchestrator/protocols"
	"logos.local/orchestrator/worker"
)

type fault struct {
	code int
	text string
}

func (f *fault) Error() string { return f.text }

type deployment struct {
	pinCloud, multipleModels          bool
	model, provider                   int64
	name, kind, privacy, providerName string
	latentDemand, azureRoute          string
	aliases                           []string
	cost                              int
	priority                          worker.QueuePriority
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
	weights  classification.Weights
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
	e = db.QueryRowContext(ctx, `SELECT coalesce(p.threshold_privacy::text,'LOCAL'),coalesce(p.threshold_cost,0),coalesce(p.priority,0),coalesce(p.threshold_latency,0),coalesce(p.threshold_accuracy,0),coalesce(p.threshold_quality,0) FROM policies p JOIN api_keys k ON k.id=$1 LEFT JOIN users u ON u.id=k.user_id
 WHERE p.id=$2 AND k.is_active AND k.internal_service IS NULL AND (p.api_key_id=k.id OR p.team_id=k.team_id OR u.role='logos_admin')`, c.ID, id).Scan(&p.privacy, &p.cost, &p.priority, &p.weights.Latency, &p.weights.Accuracy, &p.weights.Quality)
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

// Only multi-model correction caps at a minute. A single model compares true wait.
func correctedWeight(weight, span, seconds float64, multiple bool) float64 {
	if !multiple {
		return -seconds
	}
	return weight - 1.5*span*min(1.0, max(0.0, seconds)/60.0)
}

func preferSimple(d, current deployment, ready, currentReady bool) bool {
	if ready != currentReady {
		return ready
	}
	if d.provider != current.provider {
		return d.provider < current.provider
	}
	return d.model < current.model
}

func (a *API) routingReadiness(d deployment, now time.Time, estimate func(int64, string) (worker.Readiness, bool)) (worker.Readiness, bool) {
	switch d.kind {
	case "logosnode":
		return estimate(d.provider, d.name)
	case "cloud":
		seconds, available := 0.3, true
		if d.azureRoute != "" {
			seconds, available = a.azure.wait(azureTarget{d.provider, d.azureRoute}, now)
		}
		return worker.Readiness{Seconds: seconds, Tier: "warm"}, available
	default:
		return worker.Readiness{}, false
	}
}

func (a *API) bestReadyModel(all []deployment, ranked []classification.Candidate, policy policy, estimate func(int64, string) (worker.Readiness, bool)) deployment {
	if len(ranked) == 0 {
		return deployment{}
	}
	weights := map[int64]float64{}
	low, high := ranked[0].Weight, ranked[0].Weight
	for _, m := range ranked {
		weights[m.ModelID] = m.Weight
		low, high = min(low, m.Weight), max(high, m.Weight)
	}
	span := max(high-low, 0.2*max(math.Abs(high), math.Abs(low)), 1)
	simple, ettft := a.Workers.AutomaticRouting()
	best, bestReady := math.Inf(-1), false
	var chosen deployment
	now := time.Now()
	for _, d := range all {
		weight, ok := weights[d.model]
		if !ok || !policy.allows(d) {
			continue
		}
		state, available := a.routingReadiness(d, now, estimate)
		if !available {
			continue
		}
		score := weight
		if ettft {
			score = correctedWeight(weight, span, state.Seconds, len(weights) > 1)
		}
		ready := state.Tier == "warm"
		if score > best || (score == best && simple && preferSimple(d, chosen, ready, bestReady)) {
			best, bestReady, chosen = score, ready, d
		}
	}
	return chosen
}

func (a *API) choices(ctx context.Context, c identity.Caller, h http.Header, model string, payload map[string]any, requiredKind string) ([]deployment, *fault) {
	// Cache lookups, job submission and grant rechecks only inspect eligibility.
	return a.selectDeployments(ctx, c, h, model, payload, requiredKind, false)
}

func (a *API) selectDeployments(ctx context.Context, c identity.Caller, h http.Header, model string, payload map[string]any, requiredKind string, execute bool) ([]deployment, *fault) {
	if benchmark, ok := ctx.Value(benchmarkKey{}).(BenchmarkTarget); ok {
		return a.benchmarkDeployment(ctx, benchmark, model)
	}
	db := a.DB
	pin, bad := handoff(h)
	if bad != nil {
		return nil, bad
	}
	p, bad := resolvePolicy(ctx, db, h, c)
	if bad != nil {
		return nil, bad
	}
	original, _ := payload["model"].(string)
	if saved := protocols.JobVirtualModel(ctx); saved != "" {
		original = saved
	}
	if protocols.VirtualModel(model) {
		original, model = model, ""
	}
	if protocols.VirtualModel(original) {
		if bad := p.applyVirtual(original, len(h.Values("Policy")) != 0); bad != nil {
			return nil, bad
		}
	}
	all, bad := allowedDeployments(ctx, a.Candidates, c.ID)
	if bad != nil {
		return nil, bad
	}
	if problem := checkImageTools(payload, all); problem != nil {
		return nil, problem
	}
	if hints := h.Values("X-Logos-Provider"); len(hints) > 0 {
		if len(hints) != 1 || strings.Contains(hints[0], ",") {
			return nil, &fault{400, "Specify one provider"}
		}
		hint := strings.TrimSpace(hints[0])
		if hint != "" {
			_, numberErr := strconv.ParseUint(hint, 10, 64)
			var found int64
			filtered := make([]deployment, 0, len(all))
			for _, d := range all {
				if strconv.FormatInt(d.provider, 10) != hint && (numberErr == nil || !strings.EqualFold(d.providerName, hint)) {
					continue
				}
				if found != 0 && found != d.provider {
					return nil, &fault{400, "Ambiguous provider name, specify the provider ID"}
				}
				found = d.provider
				filtered = append(filtered, d)
			}
			if len(filtered) == 0 {
				return nil, &fault{403, "This provider is not permitted for the requested model"}
			}
			all = filtered
		}
	}
	if requiredKind != "" {
		all = slices.DeleteFunc(all, func(d deployment) bool { return d.kind != requiredKind })
	}
	var eligible []deployment
	var latentDemand string
	named := model != ""
	multipleModels := false
	if !named {
		if pin != nil {
			return nil, &fault{400, "A local deployment selection requires a named model"}
		}
		if a.Classifier == nil {
			return nil, &fault{503, "Model classifier unavailable"}
		}
		granted := map[int64]bool{}
		for _, d := range all {
			if p.allows(d) {
				granted[d.model] = true
			}
		}
		user, system := prompts(payload)
		p.weights.Cost = float64(p.cost)
		rankStart := time.Now()
		ranked, err := a.Classifier.Rank(ctx, classification.Policy{Threshold: p.weights, Priority: p.priority}, granted, user, system)
		a.Metrics.Classified(rankStart, len(ranked))
		if err != nil {
			return nil, &fault{503, "Model classification unavailable"}
		}
		if len(ranked) == 0 {
			return nil, &fault{404, "No permitted deployment for this request"}
		}
		multipleModels = len(ranked) > 1
		selected, problem := a.automaticDeployment(ctx, all, ranked, p, payload, execute)
		if problem != nil {
			return nil, problem
		}
		model, latentDemand = selected.name, selected.latentDemand
		if selected.kind == "cloud" {
			selected.pinCloud = true
			return []deployment{selected}, nil
		}
		all = slices.DeleteFunc(all, func(d deployment) bool { return d.kind != "logosnode" })
	}
	jobModel := protocols.JobModel(ctx)
	for _, d := range modelnames.Resolve(all, model) {
		if jobModel != 0 && d.model != jobModel {
			continue
		}
		if pin != nil && (pin.model != d.model || !pin.required[d.provider]) {
			continue
		}
		if !p.allows(d) {
			continue
		}
		if d.kind == "cloud" && pin == nil {
			d.pinCloud = strings.TrimSpace(h.Get("X-Logos-Provider")) != ""
			return []deployment{d}, nil
		}
		if d.kind == "logosnode" {
			d.priority = p.queuePriority(c)
			d.multipleModels = multipleModels
			d.latentDemand = latentDemand
			eligible = append(eligible, d)
		}
	}
	if len(eligible) == 0 {
		if pin != nil {
			return nil, &fault{404, "Selected local deployment is no longer available for this key"}
		}
		return nil, &fault{404, "No permitted deployment for this model"}
	}
	if execute && named {
		a.Workers.RecordDemand(eligible[0].name, false)
		if problem := a.awaitConnection(ctx, eligible, payload, false); problem != nil {
			return nil, problem
		}
	}
	return eligible, nil
}

func allowedDeployments(ctx context.Context, candidates *sql.Stmt, keyID int) ([]deployment, *fault) {
	rows, err := candidates.QueryContext(ctx, keyID)
	if err != nil {
		return nil, &fault{503, "Deployment catalog unavailable"}
	}
	defer rows.Close()
	var all []deployment
	for rows.Next() {
		var d deployment
		var raw []byte
		if err := rows.Scan(&d.model, &d.name, &d.provider, &d.providerName, &d.kind, &d.privacy, &d.cost, &d.azureRoute, &raw); err != nil {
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
	return all, nil
}

func (a *API) recordPreferredDemand(all []deployment, preferred int64, p policy) string {
	for _, d := range all {
		if d.model == preferred && d.kind == "logosnode" && p.allows(d) {
			a.Workers.RecordDemand(d.name, false)
			return d.name
		}
	}
	return ""
}

func (a *API) recordLatentDemand(model string) {
	if model != "" {
		a.Workers.RecordDemand(model, true)
		a.Metrics.LatentDemand(model)
	}
}
