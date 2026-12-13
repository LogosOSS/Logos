package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

type deployment struct {
	model, provider                               int
	kind, name, base, endpoint, secret, cloudKind string
	providerName, dialect, requestModel           string
	weightCost                                    int
	authName, authFormat, privacy                 string
	aliases                                       []string
	target, azureModel, headerName, headerValue   string
	extraHeaders                                  http.Header
	transcriptFormat                              string
	images                                        *imageBilling
	meter                                         *operationMeter
	schedulerPricing                              bool
	localCandidates                               []int
	// requested is the model name the caller sent when it differs
	// case-insensitively from the canonical name, for example an alias.
	requested string
}

// requestedModel is the value of log_entry.requested_model: NULL for a
// request by the canonical name.
func (d deployment) requestedModel() any {
	if d.requested == "" {
		return nil
	}
	return d.requested
}

const deploymentProjection = `SELECT m.id,m.name,p.id,p.provider_type,p.cloud_provider_type,p.base_url,
 mp.endpoint,p.auth_name,p.auth_format,region.privacy_level,coalesce(nullif(mp.api_key,''),p.api_key,''),
 coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'::json),p.name,coalesce(m.weight_cost,0)
 FROM allowed_key_model_deployments ed
 JOIN models m ON m.id=ed.model_id
 JOIN model_provider mp ON mp.model_id=ed.model_id AND mp.provider_id=ed.provider_id
 JOIN providers p ON p.id=mp.provider_id
 JOIN provider_processing_privacy region ON region.provider_id=p.id
 WHERE ed.api_key_id=$1`

const (
	deploymentOrder      = " ORDER BY p.cloud_routing_position NULLS LAST, p.name"
	exactDeploymentQuery = deploymentProjection + " AND lower(m.name)=lower($2)" + deploymentOrder
	allDeploymentsQuery  = deploymentProjection + deploymentOrder
)

func scanDeployments(ctx context.Context, stmt *sql.Stmt, args ...any) ([]deployment, error) {
	rows, err := stmt.QueryContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []deployment
	for rows.Next() {
		var d deployment
		var kind, cloud, base, endpoint, auth, format, privacy sql.NullString
		var aliases []byte
		if err := rows.Scan(&d.model, &d.name, &d.provider, &kind, &cloud, &base, &endpoint, &auth, &format, &privacy, &d.secret, &aliases, &d.providerName, &d.weightCost); err != nil {
			return nil, err
		}
		d.kind, d.cloudKind, d.base, d.endpoint = kind.String, cloud.String, base.String, endpoint.String
		d.authName, d.authFormat, d.privacy = auth.String, format.String, privacy.String
		if err := json.Unmarshal(aliases, &d.aliases); err != nil {
			return nil, err
		}
		result = append(result, d)
	}
	return result, rows.Err()
}

// Canonical names have first priority. Materialize only the requested model's permitted
// deployments for common requests. Aliases and planner replica names require the full permitted
// model namespace to break ties. Neither lookup caches grants or credentials.
func (g *Gateway) deployments(ctx context.Context, k int, requested string) ([]deployment, error) {
	direct, err := scanDeployments(ctx, g.exactDeployments, k, requested)
	if err != nil {
		return nil, err
	}
	if len(direct) > 0 {
		return resolved(direct, requested), nil
	}
	all, err := scanDeployments(ctx, g.allDeployments, k)
	if err != nil {
		return nil, err
	}
	return resolved(all, requested), nil
}

var plannerReplacer = strings.NewReplacer("/", "_", ":", "_", " ", "_")

func planner(s string) string { return strings.ToLower(plannerReplacer.Replace(strings.TrimSpace(s))) }

func resolved(all []deployment, requested string) []deployment {
	matches, ambiguous := resolveExact(all, requested)
	if !ambiguous && len(matches) == 0 && strings.HasPrefix(strings.ToLower(strings.TrimSpace(requested)), "claude-") {
		matches, _ = resolveExact(all, strings.TrimSpace(requested)[len("claude-"):])
	}
	typed := strings.TrimSpace(requested)
	for i := range matches {
		if !strings.EqualFold(typed, matches[i].name) {
			matches[i].requested = typed
		}
	}
	return matches
}

func resolveExact(all []deployment, requested string) ([]deployment, bool) {
	name := strings.ToLower(strings.TrimSpace(requested))
	if name == "" {
		return nil, false
	}
	known := map[string]bool{}
	if strings.HasPrefix(name, "planner-") {
		for _, d := range all {
			known[strings.ToLower(d.name)] = true
			known[planner(d.name)] = true
			for _, alias := range d.aliases {
				known[strings.ToLower(strings.TrimSpace(alias))] = true
				known[planner(alias)] = true
			}
		}
	}
	best := 5
	chosen := ""
	ambiguous := false
	for _, d := range all {
		rank := 5
		canonical := strings.ToLower(d.name)
		if canonical == name {
			rank = 0
		} else {
			for _, alias := range d.aliases {
				if strings.ToLower(strings.TrimSpace(alias)) == name {
					rank = 1
					break
				}
			}
			sanitized := planner(canonical)
			if rank > 1 && (name == sanitized || name == "planner-"+sanitized) {
				rank = 2
			}
			if rank > 2 {
				if suffix, ok := strings.CutPrefix(name, "planner-"+sanitized+"-"); ok && !known[sanitized+"-"+suffix] {
					if n, err := strconv.ParseUint(suffix, 10, 31); err == nil && n >= 2 {
						rank = 3
					}
				}
			}
		}
		if rank < best {
			best = rank
			chosen = d.name
			ambiguous = false
		} else if rank == best && rank < 5 && chosen != d.name {
			ambiguous = true
		}
	}
	if ambiguous || best == 5 {
		return nil, ambiguous
	}
	var matches []deployment
	for _, d := range all {
		if d.name == chosen {
			matches = append(matches, d)
		}
	}
	return matches, false
}

func (d deployment) direct() bool {
	return strings.EqualFold(strings.TrimSpace(d.kind), "cloud")
}

var imageDeploymentRE = regexp.MustCompile(`/openai/deployments/([^/?]+)`)

func imageModels(fields object) []string {
	var tools []json.RawMessage
	_ = json.Unmarshal(fields["tools"], &tools)
	var names []string
	seen := map[string]bool{}
	for _, t := range tools {
		f := parseObject(t)
		if jsonText(f["type"]) != "image_generation" {
			continue
		}
		name := strings.TrimSpace(jsonText(f["model"]))
		if name == "" {
			name = "gpt-image-1"
		}
		lower := strings.ToLower(name)
		if !seen[lower] {
			seen[lower] = true
			names = append(names, name)
		}
	}
	return names
}

func (g *Gateway) imageHeaders(ctx context.Context, keyID int, chat *deployment, fields object) (http.Header, *admissionFailure) {
	names := imageModels(fields)
	if len(names) == 0 {
		return nil, nil
	}
	if len(names) > 1 {
		return nil, &admissionFailure{status: 400, message: "A request may use one image model in its image_generation tools; this one names " + strings.Join(names, ", ") + "."}
	}
	ds, err := g.deployments(ctx, keyID, names[0])
	if err != nil {
		return nil, &admissionFailure{status: 503, message: "Gateway database unavailable", cause: err}
	}
	if len(ds) == 0 {
		return nil, &admissionFailure{status: 403, message: "The image_generation tool uses '" + names[0] + "', which this key may not use."}
	}
	chat.images = &imageBilling{modelName: names[0], size: imageToolSize(fields)}
	for _, d := range ds {
		if d.provider == chat.provider {
			chat.images.toolModel = d.model
			break
		}
	}
	if strings.EqualFold(strings.TrimSpace(chat.cloudKind), "azure") {
		for _, d := range ds {
			if d.provider == chat.provider {
				if m := imageDeploymentRE.FindStringSubmatch(d.endpoint); len(m) > 1 {
					return http.Header{"X-Ms-Oai-Image-Generation-Deployment": []string{m[1]}}, nil
				}
			}
		}
	}
	return nil, nil
}
