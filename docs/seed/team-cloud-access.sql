-- Apply after role-screenshots.sql in the disposable documentation database only.
BEGIN;

INSERT INTO providers (name, base_url, provider_type, cloud_provider_type, privacy_level,
                       auth_name, auth_format, eu_processing_verified)
SELECT v.name, v.url, 'cloud', v.kind::cloud_provider_type_enum, 'CLOUD_IN_EU_BY_US_PROVIDER',
       v.header, v.format, true
FROM (VALUES
    ('Example Anthropic', 'https://alpha.example.invalid', 'anthropic', 'x-api-key', '{}'),
    ('Example OpenAI', 'https://beta.example.invalid/v1', 'openai', 'Authorization', 'Bearer {}')
) AS v(name, url, kind, header, format)
WHERE NOT EXISTS (SELECT FROM providers WHERE base_url = v.url);

-- Both providers list the same model. Only the first gives automatic access.
INSERT INTO model_provider (provider_id, model_id, cloud_synced_provider_url, cloud_synced_model_name)
SELECT p.id, m.id, p.base_url, m.name FROM providers p CROSS JOIN models m
WHERE p.base_url IN ('https://alpha.example.invalid', 'https://beta.example.invalid/v1')
  AND m.name = 'docs-azure-model' AND m.description LIKE '%[docs-role-screenshots]'
ON CONFLICT DO NOTHING;

INSERT INTO team_provider_permissions (team_id, provider_id)
SELECT t.id, p.id FROM teams t CROSS JOIN providers p
WHERE t.name = 'Logos' AND p.base_url IN ('https://alpha.example.invalid', 'https://beta.example.invalid/v1')
ON CONFLICT DO NOTHING;

INSERT INTO team_azure_model_auto_access (team_id, provider_id)
SELECT t.id, p.id FROM teams t CROSS JOIN providers p
WHERE t.name = 'Logos' AND p.base_url = 'https://alpha.example.invalid'
ON CONFLICT DO NOTHING;

-- The key includes local workers but only auto-allows the example model on one cloud provider.
INSERT INTO api_keys (key_value, name, key_type, team_id, environment, is_active, log, settings,
                      use_custom_permissions, all_local_providers)
SELECT 'lg-docs-custom-example', 'Research key', 'application', id, 'docs-role-screenshots',
       true, 'BILLING', '{}', true, true
FROM teams WHERE name = 'Logos'
ON CONFLICT (key_value) DO UPDATE SET use_custom_permissions = true, all_local_providers = true;

DELETE FROM api_key_model_permissions
WHERE api_key_id IN (SELECT id FROM api_keys WHERE key_value = 'lg-docs-custom-example')
  AND model_id IN (SELECT id FROM models WHERE name = 'docs-azure-model');

INSERT INTO api_key_provider_permissions (api_key_id, provider_id, all_synced_models)
SELECT k.id, p.id, true FROM api_keys k CROSS JOIN providers p
WHERE k.key_value = 'lg-docs-custom-example' AND p.base_url = 'https://beta.example.invalid/v1'
ON CONFLICT (api_key_id, provider_id) DO UPDATE SET all_synced_models = true;

INSERT INTO teams (name, privacy_scope, all_local_providers)
SELECT 'Campus Research', 'LOCAL', true WHERE NOT EXISTS (SELECT FROM teams WHERE name = 'Campus Research');

INSERT INTO team_model_permissions (team_id, model_id)
SELECT t.id, m.id FROM teams t CROSS JOIN models m
WHERE t.name = 'Campus Research' AND m.name = 'docs-azure-model'
ON CONFLICT DO NOTHING;

COMMIT;
