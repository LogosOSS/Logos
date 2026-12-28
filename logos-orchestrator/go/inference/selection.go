package inference

import (
	"context"
	"database/sql"
	"encoding/json"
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
	model, provider, totalVRAMMB      int64
	name, kind, privacy, providerName string
	latentDemand, azureRoute          string
	aliases                           []string
	cost                              int
	priority                          worker.QueuePriority
	workflow                          sloAttribution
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
	affinity map[int64]int64
	weights  classification.Weights
	privacy  string
	cost     int
}

var privacyLevels = []string{"LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_IN_EU_BY_US_PROVIDER", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "THIRD_PARTY_HARDWARE"}

// teamPolicy holds the thresholds of a request. The privacy ceiling comes from the privacy scope of the team of
// the key; a virtual model name can only tighten it. Stored policies and the Policy header no longer exist.
func teamPolicy(c identity.Caller) policy {
	return policy{privacy: teamPrivacy(c), cost: -1024}
}

func (p policy) allows(d deployment) bool {
	threshold := max(0, slices.Index(privacyLevels, p.privacy))
	rank := slices.Index(privacyLevels, d.privacy)
	return rank >= 0 && rank <= threshold && (p.cost == 1024 || p.cost == -1024 || d.cost >= p.cost)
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
	p := teamPolicy(c)
	slo := resolveSLO(ctx, db, c, h)
	original, _ := payload["model"].(string)
	if saved := protocols.JobVirtualModel(ctx); saved != "" {
		original = saved
	}
	if protocols.VirtualModel(model) {
		original, model = model, ""
	}
	if protocols.VirtualModel(original) {
		if bad := p.applyVirtual(original, true); bad != nil {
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
		ranked, err := a.Classifier.Rank(ctx, classification.Policy{Threshold: p.weights}, granted, user, system)
		a.Metrics.Classified(rankStart, len(ranked))
		if err != nil {
			return nil, &fault{503, "Model classification unavailable"}
		}
		if len(ranked) == 0 {
			return nil, &fault{404, "No permitted deployment for this request"}
		}
		multipleModels = len(ranked) > 1
		if simple, _ := a.Workers.AutomaticRouting(); execute && multipleModels && !simple {
			ids := make([]int64, len(ranked))
			for i, candidate := range ranked {
				ids[i] = candidate.ModelID
			}
			p.affinity = a.Workers.PrefixProviders(c.ID, payload, ids)
		}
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
			d.priority = queuePriority(c, slo)
			d.workflow = slo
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
		if err := rows.Scan(&d.model, &d.name, &d.provider, &d.providerName, &d.kind, &d.privacy, &d.cost, &d.totalVRAMMB, &d.azureRoute, &raw); err != nil {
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
