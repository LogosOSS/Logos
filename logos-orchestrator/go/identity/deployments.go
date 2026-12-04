package identity

// EffectiveDeploymentsSQL takes the ID of an authenticated key as $1. Ordinary
// keys inherit the schema's deployment grants. Agent service credentials can
// use the fleet's unreserved local providers while their backing key is active.
const EffectiveDeploymentsSQL = `WITH effective_deployments AS (
 SELECT model_id,provider_id FROM allowed_key_model_deployments WHERE api_key_id=$1
 UNION ALL
 SELECT mp.model_id,mp.provider_id FROM model_provider mp JOIN providers p ON p.id=mp.provider_id
 WHERE p.provider_type='logosnode' AND NOT p.reserved AND EXISTS (
 SELECT FROM api_keys k WHERE k.id=$1 AND k.is_active AND k.internal_service='agent')
) `
