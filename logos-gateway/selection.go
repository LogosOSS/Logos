package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

var privacyLevels = []string{"LOCAL", "CLOUD_IN_EU_BY_EU_PROVIDER", "CLOUD_IN_EU_BY_US_PROVIDER", "CLOUD_NOT_IN_EU_BY_US_PROVIDER", "THIRD_PARTY_HARDWARE"}

type namedPolicy struct {
	privacy string
	cost    int
}

func (g *Gateway) requestedPolicy(ctx context.Context, k gatewayKey, h http.Header) (namedPolicy, *admissionFailure) {
	p := namedPolicy{privacy: "CLOUD_NOT_IN_EU_BY_US_PROVIDER", cost: -1024}
	values := h.Values("Policy")
	if len(values) == 0 {
		return p, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(values[0]), 10, 64)
	if len(values) != 1 || err != nil {
		return p, &admissionFailure{400, "policy header must be an integer", nil}
	}
	err = g.db.QueryRowContext(ctx, `SELECT coalesce(p.threshold_privacy::text,'LOCAL'),coalesce(p.threshold_cost,0)
		FROM policies p JOIN api_keys ak ON ak.id=$1 LEFT JOIN users u ON u.id=ak.user_id
		WHERE p.id=$2 AND ak.is_active AND (p.api_key_id=ak.id OR p.team_id=ak.team_id OR u.role='logos_admin')`, k.id, id).Scan(&p.privacy, &p.cost)
	if errors.Is(err, sql.ErrNoRows) {
		return p, &admissionFailure{404, "Policy not found for this process", nil}
	}
	if err != nil {
		return p, &admissionFailure{503, "Policy lookup unavailable", err}
	}
	return p, nil
}

func privacyRank(value string, unknown int) int {
	for i, level := range privacyLevels {
		if level == value {
			return i
		}
	}
	return unknown
}

func eligibleNamed(d deployment, policy namedPolicy, op string) bool {
	// +/-1024 refer to the best/worst cost weight among eligible models.
	// For a named model both extremes resolve to its own weight.
	return privacyRank(d.privacy, len(privacyLevels)-1) <= privacyRank(policy.privacy, 0) &&
		(policy.cost == 1024 || policy.cost == -1024 || d.weightCost >= policy.cost) &&
		(!strings.HasPrefix(op, "images/") || d.direct())
}

func chooseNamed(ds []deployment, policy namedPolicy, hint, op string) (deployment, *admissionFailure) {
	const noModel = "No permitted deployment for this model"
	if len(ds) == 0 {
		return deployment{}, &admissionFailure{404, noModel, nil}
	}
	var chosen deployment
	matched := hint == ""
	pinnedProvider := 0
	var schedulerPricing bool
	_, numericHint := strconv.ParseUint(hint, 10, 64)
	for _, d := range ds {
		// Local candidates and native Messages deployments use the scheduler's non-token tariffs.
		endpoint, _, _ := strings.Cut(d.endpoint, "?")
		schedulerPricing = schedulerPricing || !d.direct() || strings.EqualFold(d.cloudKind, "anthropic") ||
			strings.HasSuffix(strings.TrimRight(endpoint, "/"), "/anthropic/v1/messages")
		if hint != "" && hint != strconv.Itoa(d.provider) && (numericHint == nil || !strings.EqualFold(hint, d.providerName)) {
			continue
		}
		if hint != "" && pinnedProvider != 0 && pinnedProvider != d.provider {
			return deployment{}, &admissionFailure{400, "Ambiguous provider name, specify the provider ID", nil}
		}
		pinnedProvider = d.provider
		matched = true
		if !eligibleNamed(d, policy, op) {
			continue
		}
		if chosen.provider == 0 || (d.direct() && !chosen.direct()) || (!d.direct() && !chosen.direct() && d.provider < chosen.provider) {
			chosen = d
		}
	}
	if !matched {
		return deployment{}, &admissionFailure{403, "This provider is not permitted for the requested model", nil}
	}
	if chosen.provider == 0 {
		return deployment{}, &admissionFailure{404, noModel, nil}
	}
	if !chosen.direct() && hint == "" {
		// Let the scheduler choose among the permitted workers using its live queue.
		// The fresh ACL and the policy must still hold when it executes the request.
		for _, d := range ds {
			if !d.direct() && d.model == chosen.model && eligibleNamed(d, policy, op) {
				chosen.localCandidates = append(chosen.localCandidates, d.provider)
			}
		}
	}
	chosen.schedulerPricing = schedulerPricing
	return chosen, nil
}

func (g *Gateway) namedDeployment(ctx context.Context, k gatewayKey, h http.Header, model, op string) (deployment, *admissionFailure) {
	ds, err := g.deployments(ctx, k.id, model)
	if err != nil {
		return deployment{}, &admissionFailure{503, "Gateway database unavailable", err}
	}
	policy, failed := g.requestedPolicy(ctx, k, h)
	if failed != nil {
		return deployment{}, failed
	}
	hints := h.Values("X-Logos-Provider")
	if len(hints) > 1 {
		return deployment{}, &admissionFailure{400, "Specify one provider", nil}
	}
	hint := strings.TrimSpace(h.Get("X-Logos-Provider"))
	// Worker-affinity credentials are validated against the active job and live
	// worker session by the local scheduler. They can only select a granted GPU deployment.
	if h.Get("X-Logos-Benchmark-Job-Id") != "" || h.Get("X-Logos-Benchmark-Provider-Id") != "" || h.Get("X-Logos-Benchmark-Token") != "" {
		pin := h.Get("X-Logos-Benchmark-Provider-Id")
		for _, d := range ds {
			if !d.direct() && pin == strconv.Itoa(d.provider) && (hint == "" || hint == pin || strings.EqualFold(hint, d.providerName)) {
				return chooseNamed([]deployment{d}, policy, pin, op)
			}
		}
		return deployment{}, &admissionFailure{401, "Invalid benchmark worker affinity", nil}
	}
	return chooseNamed(ds, policy, hint, op)
}
