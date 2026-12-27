package identity

import (
	"context"
	"database/sql"
)

// effectiveDeploymentsSQL takes the ID of an authenticated key as $1. Ordinary
// keys inherit the schema's deployment grants. Agent service credentials can
// use the fleet's unreserved local providers while their backing key is active.
const effectiveDeploymentsSQL = `WITH effective_deployments AS (
 SELECT model_id,provider_id FROM allowed_key_model_deployments WHERE api_key_id=$1
 UNION ALL
 SELECT mp.model_id,mp.provider_id FROM model_provider mp JOIN providers p ON p.id=mp.provider_id
 WHERE p.provider_type='logosnode' AND NOT p.reserved AND EXISTS (
 SELECT FROM api_keys k WHERE k.id=$1 AND k.is_active AND k.internal_service='agent')
) `

// Only the fixed projections below can be selected. Always bind the authenticated
// key first, separately from any filters for the projection.
type deploymentQuery string

func (q deploymentQuery) Query(ctx context.Context, db *sql.DB, key int, filters ...any) (*sql.Rows, error) {
	return db.QueryContext(ctx, string(q), append([]any{key}, filters...)...)
}

const (
	GrantedModels       deploymentQuery = effectiveDeploymentsSQL + `SELECT m.name,coalesce(m.description,''),coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'::json),m.recommended_default FROM models m WHERE EXISTS (SELECT FROM effective_deployments d WHERE d.model_id=m.id) ORDER BY m.id`
	InferenceCandidates deploymentQuery = effectiveDeploymentsSQL + `SELECT m.id,m.name,p.id,coalesce(p.name,''),p.provider_type::text,region.privacy_level::text,coalesce(m.weight_cost,0),coalesce(p.total_vram_mb,0),
 CASE WHEN p.provider_type='cloud' AND coalesce(p.cloud_provider_type='azure',
    p.base_url ~* '^[[:space:]]*(https?://)?([a-z0-9-]+[.])*openai[.]azure[.]com(:[0-9]+)?([/?#]|$)')
 THEN coalesce((SELECT 'route:' || substring(mp.endpoint from '/deployments/([^/?]+)')
    FROM model_provider mp WHERE mp.provider_id=p.id AND mp.model_id=m.id), 'model:' || m.id::text)
 ELSE '' END,
 coalesce((SELECT json_agg(a.alias ORDER BY a.alias) FROM model_aliases a WHERE a.model_id=m.id),'[]'::json)
 FROM effective_deployments g JOIN models m ON m.id=g.model_id JOIN providers p ON p.id=g.provider_id
 JOIN provider_processing_privacy region ON region.provider_id=p.id
 WHERE NOT EXISTS(SELECT FROM nightly_benchmarks n WHERE n.recovery->>'provider_id'=p.id::text
 AND (coalesce(n.recovery->>'model_scoped','false')<>'true' OR n.recovery->>'model'=m.name))
 AND NOT EXISTS(SELECT FROM maintenance_calibration c WHERE c.provider_id=p.id)
 AND NOT EXISTS(SELECT FROM maintenance_benchmark b LEFT JOIN jobs j ON j.id=b.job_id WHERE b.provider_id=p.id
 AND coalesce(nullif(j.request_payload->>'model',''),m.name)=m.name) ORDER BY m.id,p.id`
	LocalPlacements deploymentQuery = effectiveDeploymentsSQL + `SELECT DISTINCT m.id,p.id FROM effective_deployments d JOIN providers p ON p.id=d.provider_id JOIN models m ON m.id=d.model_id WHERE p.provider_type='logosnode' AND m.name=$2 ORDER BY p.id,m.id`
	WarmupProviders deploymentQuery = effectiveDeploymentsSQL + `SELECT DISTINCT g.provider_id FROM effective_deployments g
 JOIN models m ON m.id=g.model_id JOIN providers p ON p.id=g.provider_id WHERE m.name=$2 AND p.provider_type='logosnode'
 ORDER BY g.provider_id`
)
