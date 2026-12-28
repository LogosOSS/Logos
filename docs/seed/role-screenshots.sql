-- Role-guide documentation seed for docs.
--
-- Idempotent. Safe to re-run. Tags demo traffic with
-- environment = 'docs-role-screenshots' so a wipe is precise.
--
-- Prefer the throwaway screenshots compose DB (`doks-db`). Against a shared
-- development database the seed only deletes docs-namespaced providers /
-- models that are exclusive to those providers — it never
-- overwrites an existing team's budget/limits just because it is named
-- "Logos".
--
-- Prerequisite: log in once as tobias.wasner, alexandra.szuminska, and
-- henriette.huhn (password: password) so Keycloak sync has created the
-- users rows. See docs/AGENTS.md.
--
-- Apply (screenshots compose example):
--   docker exec -i doks-db psql -U postgres -d logosdb < docs/seed/role-screenshots.sql

BEGIN;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM users WHERE username = 'tobias.wasner')
       OR NOT EXISTS (SELECT 1 FROM users WHERE username = 'alexandra.szuminska')
       OR NOT EXISTS (SELECT 1 FROM users WHERE username = 'henriette.huhn')
    THEN
        RAISE EXCEPTION
            'required Keycloak users missing — log in once as tobias.wasner, alexandra.szuminska, and henriette.huhn, then re-run (see docs/AGENTS.md)';
    END IF;
END $$;

-- ---------------------------------------------------------------------------
-- Wipe previous docs-role-screenshots run
-- ---------------------------------------------------------------------------
DELETE FROM providers WHERE name = 'Docs Secondary Worker';

DELETE FROM nightly_benchmarks
WHERE model_provider_id IN (
    SELECT mp.id FROM model_provider mp
    JOIN providers p ON p.id = mp.provider_id
    WHERE p.name = 'Docs Local Worker'
);

DELETE FROM usage_tokens
WHERE log_entry_id IN (
    SELECT id FROM log_entry WHERE environment = 'docs-role-screenshots'
);
DELETE FROM log_entry WHERE environment = 'docs-role-screenshots';

DELETE FROM batch_objects
WHERE upstream_id LIKE 'batch_docs_%'
   OR filename LIKE 'docs-role-screenshots%';

DELETE FROM agent_sessions
WHERE created_by = 'docs-role-screenshots';
DELETE FROM agent_workspaces
WHERE created_by = 'docs-role-screenshots';

-- Docs AI-workflow demo (commit_sha is the wipe namespace; short form abc123d).
-- Do not delete team_repositories rows — on a shared DB the Logos team may
-- already link the same slug for real use; only replace the docs analysis.
-- abc122d is the earlier analysis whose reviews the current one carries over
-- or re-proposes.
DELETE FROM ai_llm_call_recommendations
WHERE analysis_id IN (
    SELECT id FROM ai_workflow_analyses
    WHERE commit_sha IN ('abc123docsrolescreenshots', 'abc122docsrolescreenshots')
);
DELETE FROM ai_workflows
WHERE analysis_id IN (
    SELECT id FROM ai_workflow_analyses
    WHERE commit_sha IN ('abc123docsrolescreenshots', 'abc122docsrolescreenshots')
);
DELETE FROM ai_workflow_analyses
WHERE commit_sha IN ('abc123docsrolescreenshots', 'abc122docsrolescreenshots');

-- Demo models: only remove catalogue rows that are exclusive to the Docs
-- providers (never delete a pre-existing model that also has other providers).
DELETE FROM model_aliases
WHERE model_id IN (
    SELECT m.id FROM models m
    WHERE m.name IN (
        'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
    )
      AND EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
      AND NOT EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name NOT IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
);
DELETE FROM model_capabilities
WHERE model_id IN (
    SELECT m.id FROM models m
    WHERE m.name IN (
        'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
    )
      AND EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
      AND NOT EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name NOT IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
);
DELETE FROM token_prices
WHERE model_id IN (
    SELECT m.id FROM models m
    WHERE m.name IN (
        'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
    )
      AND EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
      AND NOT EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name NOT IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
);
DELETE FROM team_model_permissions
WHERE model_id IN (
    SELECT m.id FROM models m
    WHERE m.name IN (
        'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
    )
      AND EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
      AND NOT EXISTS (
          SELECT 1 FROM model_provider mp
          JOIN providers p ON p.id = mp.provider_id
          WHERE mp.model_id = m.id
            AND p.name NOT IN ('Docs Cloud (EU)', 'Docs Local Worker')
      )
);
DELETE FROM team_provider_permissions
WHERE provider_id IN (SELECT id FROM providers WHERE name IN (
    'Docs Cloud (EU)', 'Docs Local Worker'
));
DELETE FROM model_provider
WHERE provider_id IN (SELECT id FROM providers WHERE name IN (
    'Docs Cloud (EU)', 'Docs Local Worker'
));
DELETE FROM models m
WHERE m.name IN (
    'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
)
  AND NOT EXISTS (SELECT 1 FROM model_provider mp WHERE mp.model_id = m.id);
DELETE FROM providers WHERE name IN (
    'Docs Cloud (EU)', 'Docs Cloud (Global)', 'Docs Local Worker'
);

DELETE FROM api_keys WHERE name LIKE 'docs-role-%';
-- Keep an existing "Logos" team (common on long-lived DBs); only remove
-- memberships we added for the three screenshot users when re-seeding keys
-- would otherwise leave orphaned docs-role keys. Members stay.

-- Prefer a team named "Logos" if one already exists (matches existing shots);
-- otherwise create the docs team under that display name for a fresh DB.
INSERT INTO teams (
    name,
    default_cloud_rpm_limit, default_cloud_tpm_limit,
    default_local_rpm_limit, default_local_tpm_limit,
    default_monthly_budget_micro_cents, team_monthly_budget_micro_cents,
    show_on_public_stats, public_category, privacy_scope
)
SELECT
    'Logos',
    5, 10000,
    5, 10000,
    100000000,   -- $1.00 key default / month
    500000000,   -- $5.00 team member budget / month
    TRUE, 'Research', 'EU'  -- Settings tab shows the public stats opt-in filled
WHERE NOT EXISTS (SELECT 1 FROM teams WHERE name = 'Logos');

-- Members: Alexandra owns; Tobias + Henriette are members.
-- Do not overwrite budget/limits on a pre-existing "Logos" team — only the
-- INSERT above sets demo defaults on a freshly created team.
INSERT INTO team_members (user_id, team_id, is_owner)
SELECT u.id, t.id, (u.username = 'alexandra.szuminska')
FROM users u
CROSS JOIN teams t
WHERE t.name = 'Logos'
  AND u.username IN ('tobias.wasner', 'alexandra.szuminska', 'henriette.huhn')
ON CONFLICT (user_id, team_id) DO UPDATE
SET is_owner = EXCLUDED.is_owner;

-- Developer keys (one per user) + one application key for the team.
INSERT INTO api_keys (key_value, name, key_type, team_id, user_id, is_active, log, settings)
SELECT
    'lg-docs-' || u.username,
    'docs-role-' || u.username || '-key',
    'developer',
    t.id,
    u.id,
    true,
    'BILLING',
    jsonb_build_object(
        'budget_limit_micro_cents', 100000000,
        'cloud_rpm_limit', 5,
        'cloud_tpm_limit', 10000,
        'local_rpm_limit', 5,
        'local_tpm_limit', 10000
    )
FROM users u
CROSS JOIN teams t
WHERE t.name = 'Logos'
  AND u.username IN ('tobias.wasner', 'alexandra.szuminska', 'henriette.huhn')
  AND NOT EXISTS (
      SELECT 1 FROM api_keys k
      WHERE k.name = 'docs-role-' || u.username || '-key'
  );

INSERT INTO api_keys (key_value, name, key_type, team_id, user_id, environment, is_active, log, settings)
SELECT
    'lg-docs-app-logos',
    'docs-role-logos-app-key',
    'application',
    t.id,
    NULL,
    'production',
    true,
    'BILLING',
    '{}'::jsonb
FROM teams t
WHERE t.name = 'Logos'
  AND NOT EXISTS (SELECT 1 FROM api_keys WHERE name = 'docs-role-logos-app-key');

-- If the application key already exists from an earlier seed run, keep its
-- environment aligned with what the statistics caller chips expect to show.
UPDATE api_keys
SET environment = 'production'
WHERE name = 'docs-role-logos-app-key'
  AND (environment IS NULL OR environment = '-' OR char_length(environment) = 0);

-- Providers + models (names match the committed shots' catalogue style).
INSERT INTO providers (name, base_url, provider_type, cloud_provider_type, privacy_level, auth_name, auth_format, eu_processing_verified)
SELECT v.name, v.base_url, v.provider_type, v.cloud_provider_type, v.privacy_level, v.auth_name, v.auth_format, v.privacy_level = 'CLOUD_IN_EU_BY_US_PROVIDER'
FROM (VALUES
    ('Docs Cloud (EU)', 'https://example.invalid/openai', 'cloud'::provider_type_enum,
     'azure'::cloud_provider_type_enum, 'CLOUD_IN_EU_BY_US_PROVIDER'::threshold_enum, 'api-key', '{}'),
    ('Docs Cloud (Global)', 'https://global.example.invalid/v1', 'cloud'::provider_type_enum,
     'openai'::cloud_provider_type_enum, 'CLOUD_NOT_IN_EU_BY_US_PROVIDER'::threshold_enum, 'Authorization', 'Bearer {}'),
    ('Docs Local Worker', 'http://logosnode.invalid', 'logosnode'::provider_type_enum,
     NULL::cloud_provider_type_enum, 'LOCAL'::threshold_enum, 'Authorization', 'Bearer {}')
) AS v(name, base_url, provider_type, cloud_provider_type, privacy_level, auth_name, auth_format)
WHERE NOT EXISTS (SELECT 1 FROM providers p WHERE p.name = v.name)
ORDER BY v.name;

-- Synthetic cap and usage for the namespaced cloud provider. Never target a real provider.
INSERT INTO provider_spend_policies (provider_id, effective_month, limit_micro_cents)
SELECT p.id, (date_trunc('month', CURRENT_TIMESTAMP AT TIME ZONE 'UTC') + v.month_offset)::date, v.limit_micro_cents
FROM providers p
CROSS JOIN (VALUES (interval '0 month', 40000000000::bigint), (interval '1 month', 50000000000::bigint))
    AS v(month_offset, limit_micro_cents)
WHERE p.name = 'Docs Cloud (EU)' AND p.base_url = 'https://example.invalid/openai'
ON CONFLICT (provider_id, effective_month) DO NOTHING;

INSERT INTO log_entry (provider_id, timestamp_request, result_status, cost_finalized,
                       settled_cost_micro_cents, environment, request_id)
SELECT id, clock_timestamp(), 'success', true, 8725000000, 'docs-role-screenshots', 'docs-provider-cap-history'
  FROM providers WHERE name = 'Docs Cloud (EU)' AND base_url = 'https://example.invalid/openai'
ON CONFLICT DO NOTHING;

-- Display a configured key in the provider dialogs with a nonfunctional example.
UPDATE providers SET api_key = 'docs-example-cloud-key'
WHERE name = 'Docs Cloud (EU)' AND base_url = 'https://example.invalid/openai';

-- Documentation-only worker identity for nightly-worker.mjs. This worker
-- reports example telemetry but rejects inference and control commands.
UPDATE providers
SET api_key = 'docs-role-screenshots-worker'
WHERE name = 'Docs Local Worker';

INSERT INTO models (name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
SELECT v.*
FROM (VALUES
    ('llama-3.1-8b-instruct', 8, 8, 8, 8, 'chat,fast',
     'Small general-purpose chat model for everyday workloads.'),
    ('qwen-2.5-72b-instruct', 0, 0, 0, 0, 'chat,reasoning',
     'Large instruction-tuned model with strong reasoning.'),
    ('mistral-small-3.2-24b', -8, -8, -8, -8, 'chat,cost-efficient',
     'Balanced model for cost-efficient production traffic.')
) AS v(name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
WHERE NOT EXISTS (SELECT 1 FROM models m WHERE m.name = v.name);

UPDATE models SET profile_ratings = v.ratings::jsonb
FROM (VALUES
    ('llama-3.1-8b-instruct', '{"latency":5,"quality":3,"price":4}'),
    ('qwen-2.5-72b-instruct', '{"latency":2,"quality":5,"price":2}'),
    ('mistral-small-3.2-24b', '{"latency":4,"quality":3,"price":5}')
) AS v(name, ratings)
WHERE models.name = v.name
  AND (models.profile_ratings IS NULL OR models.profile_ratings = '{}'::jsonb);

-- The recommended default model that coding tools start on. Only set when no
-- model carries the flag yet, so a shared database keeps its own default.
UPDATE models SET recommended_default = true
WHERE name = 'qwen-2.5-72b-instruct'
  AND NOT EXISTS (SELECT 1 FROM models WHERE recommended_default);

-- Retired demo model: created here, given usage below, then deleted at the
-- end of the seed. The delete trigger stamps its name onto the usage rows,
-- so the statistics page shows the usage as a trash-marked deleted-model
-- entry. Catalog-only on purpose (no providers, no permissions): it never
-- appears in the model list or in routing.
--
-- The description carries the [docs-role-screenshots] marker. On a shared
-- development database a real model may already use the name gpt-4o-mini
-- (perhaps with no provider link yet); the marker is what scopes the usage
-- insert and the delete below to the row this seed run created, so an
-- existing model of the same name is neither polluted with demo usage nor
-- removed.
INSERT INTO models (name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
SELECT 'gpt-4o-mini', 0, 0, 0, 0, 'chat',
       'Fast general-purpose model. [docs-role-screenshots]'
WHERE NOT EXISTS (SELECT 1 FROM models m WHERE m.name = 'gpt-4o-mini');

INSERT INTO model_capabilities (model_id, supports_function_calling, supports_vision, supports_reasoning)
SELECT m.id,
       true,
       (m.name LIKE 'mistral%'),
       (m.name LIKE 'qwen%')
FROM models m
WHERE m.name IN ('llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b')
  AND NOT EXISTS (SELECT 1 FROM model_capabilities c WHERE c.model_id = m.id);

INSERT INTO model_aliases (model_id, alias)
SELECT m.id, a.alias
FROM models m
JOIN (VALUES
    ('llama-3.1-8b-instruct', 'llama-3.1-8b'),
    ('qwen-2.5-72b-instruct', 'qwen-72b'),
    ('mistral-small-3.2-24b', 'mistral-3.2'),
    ('llama-3.1-8b-instruct', 'local-default')
) AS a(model_name, alias) ON a.model_name = m.name
WHERE NOT EXISTS (
    SELECT 1 FROM model_aliases ma WHERE lower(ma.alias) = lower(a.alias)
);

INSERT INTO model_provider (provider_id, model_id)
SELECT p.id, m.id
FROM models m
CROSS JOIN providers p
WHERE m.name IN ('llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b')
  AND p.name = 'Docs Local Worker'
  AND NOT EXISTS (
      SELECT 1 FROM model_provider mp
      WHERE mp.model_id = m.id AND mp.provider_id = p.id
  );

INSERT INTO model_provider (provider_id, model_id)
SELECT p.id, m.id
FROM models m
CROSS JOIN providers p
WHERE m.name = 'llama-3.1-8b-instruct'
  AND p.name = 'Docs Cloud (EU)'
  AND NOT EXISTS (
      SELECT 1 FROM model_provider mp
      WHERE mp.model_id = m.id AND mp.provider_id = p.id
  );

-- Batch status on the Providers page: the cloud deployment of the model was
-- probed and its batch deployment accepted a batch.
INSERT INTO provider_model_batch_eligibility
    (provider_id, model_id, eligible, detail, checked_at, batch_deployment, source)
SELECT p.id, m.id, true, 'llama-31-8b-batch: The Batch API accepted this deployment.',
       now() - interval '2 hours', 'llama-31-8b-batch', 'probe'
FROM models m
CROSS JOIN providers p
WHERE m.name = 'llama-3.1-8b-instruct'
  AND p.name = 'Docs Cloud (EU)'
ON CONFLICT (provider_id, model_id) DO UPDATE
    SET eligible = EXCLUDED.eligible,
        detail = EXCLUDED.detail,
        checked_at = EXCLUDED.checked_at,
        batch_deployment = EXCLUDED.batch_deployment,
        source = EXCLUDED.source;

INSERT INTO team_model_permissions (team_id, model_id)
SELECT t.id, m.id
FROM teams t
CROSS JOIN models m
WHERE t.name = 'Logos'
  AND m.name IN ('llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b')
ON CONFLICT DO NOTHING;

-- The team also holds a grant on the alias local-default. The grant follows
-- the alias when an administrator moves it to another model.
INSERT INTO team_alias_permissions (team_id, alias_id)
SELECT t.id, a.id
FROM teams t
JOIN model_aliases a ON a.alias = 'local-default'
WHERE t.name = 'Logos'
ON CONFLICT DO NOTHING;

INSERT INTO team_provider_permissions (team_id, provider_id)
SELECT t.id, p.id
FROM teams t
CROSS JOIN providers p
WHERE t.name = 'Logos'
  AND p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
ON CONFLICT DO NOTHING;

-- Shown in the Access matrix and expanded default key, with no manual model
-- grant. Put it on a second allowed host to demonstrate pair scoping in docs.
INSERT INTO models (name, weight_latency, weight_accuracy, weight_cost, weight_quality, tags, description)
SELECT 'docs-azure-model', 0, 0, 0, 0, 'chat',
       'Example Azure deployment. [docs-role-screenshots]'
WHERE NOT EXISTS (SELECT 1 FROM models WHERE name = 'docs-azure-model');

INSERT INTO model_provider (provider_id, model_id, endpoint, azure_synced_endpoint, azure_synced_provider_url)
SELECT p.id, m.id,
       CASE WHEN p.cloud_provider_type = 'azure' THEN 'docs-azure-model' END,
       CASE WHEN p.cloud_provider_type = 'azure' THEN 'docs-azure-model' END,
       CASE WHEN p.cloud_provider_type = 'azure' THEN p.base_url END
FROM providers p
CROSS JOIN models m
WHERE p.name IN ('Docs Cloud (EU)', 'Docs Local Worker')
  AND m.name = 'docs-azure-model'
  AND m.description LIKE '%[docs-role-screenshots]'
ON CONFLICT (provider_id, model_id) DO NOTHING;

INSERT INTO team_azure_model_auto_access (team_id, provider_id)
SELECT tpp.team_id, tpp.provider_id
FROM team_provider_permissions tpp
JOIN teams t ON t.id = tpp.team_id
JOIN providers p ON p.id = tpp.provider_id
WHERE t.name = 'Logos' AND p.name = 'Docs Cloud (EU)'
ON CONFLICT DO NOTHING;

-- Usage + finalized cost → billing chart, statistics KPIs, My Workspace bars, team budget.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_forwarding, time_at_first_token, timestamp_response,
    was_cold_start, queue_depth_at_enqueue, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents, reasoning_effort
)
SELECT
    'docs-role-req-' || g.n,
    k.id,
    m.id,
    p.id,
    'success',
    date_trunc('day', now()) - (((g.n % 16) + 1) || ' days')::interval + ((g.n % 5) || ' hours')::interval,
    date_trunc('day', now()) - (((g.n % 16) + 1) || ' days')::interval + ((g.n % 5) || ' hours')::interval + interval '1 second',
    date_trunc('day', now()) - (((g.n % 16) + 1) || ' days')::interval + ((g.n % 5) || ' hours')::interval + interval '1.2 seconds',
    date_trunc('day', now()) - (((g.n % 16) + 1) || ' days')::interval + ((g.n % 5) || ' hours')::interval + interval '2 seconds',
    false,
    0,
    k.user_id,
    k.team_id,
    'docs-role-screenshots',
    true,
    true,
    100000 + (g.n * 7000),   -- ~$0.10–$0.20-ish micro-cents spread across the month
    CASE WHEN g.n % 2 = 0 THEN 'medium' END
FROM generate_series(1, 48) AS g(n)
JOIN api_keys k ON k.name = 'docs-role-tobias.wasner-key'
JOIN models m ON m.name = 'llama-3.1-8b-instruct'
JOIN providers p ON p.name = 'Docs Cloud (EU)';

-- Recent in-window traffic so My Workspace rate-limit bars show used > 0.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_forwarding, time_at_first_token, timestamp_response,
    was_cold_start, queue_depth_at_enqueue, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents
)
SELECT
    'docs-role-rl-' || u.username || '-' || g.n,
    k.id,
    m.id,
    CASE WHEN g.n % 2 = 0 THEN pc.id ELSE pl.id END,
    'success',
    now() - (g.n || ' seconds')::interval,
    now() - (g.n || ' seconds')::interval + interval '0.2 seconds',
    now() - (g.n || ' seconds')::interval + interval '0.3 seconds',
    now() - (g.n || ' seconds')::interval + interval '0.8 seconds',
    false, 0, u.id, k.team_id, 'docs-role-screenshots',
    true, true, 50000
FROM users u
JOIN api_keys k ON k.user_id = u.id AND k.name = 'docs-role-' || u.username || '-key'
CROSS JOIN generate_series(1, 3) AS g(n)
JOIN models m ON m.name = 'qwen-2.5-72b-instruct'
JOIN providers pc ON pc.name = 'Docs Cloud (EU)'
JOIN providers pl ON pl.name = 'Docs Local Worker'
WHERE u.username IN ('tobias.wasner', 'alexandra.szuminska', 'henriette.huhn');

-- A few application-key requests so Statistics Recent requests can show the
-- environment chip (key icon + "production") next to the team. The
-- application sends the alias mistral-3.2, so the feed shows "via mistral-3.2".
-- These rows are newer than the rate-limit rows, so they are on the first page.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_forwarding, time_at_first_token, timestamp_response,
    was_cold_start, queue_depth_at_enqueue, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents, requested_model
)
SELECT
    'docs-role-app-' || g.n,
    k.id,
    m.id,
    p.id,
    'success',
    now() - make_interval(secs => g.n * 0.2),
    now() - make_interval(secs => g.n * 0.2) + interval '0.2 seconds',
    now() - make_interval(secs => g.n * 0.2) + interval '0.3 seconds',
    now() - make_interval(secs => g.n * 0.2) + interval '0.9 seconds',
    false, 0, NULL, k.team_id, 'docs-role-screenshots',
    true, true, 42000, 'mistral-3.2'
FROM generate_series(1, 3) AS g(n)
JOIN api_keys k ON k.name = 'docs-role-logos-app-key'
JOIN models m ON m.name = 'mistral-small-3.2-24b'
JOIN providers p ON p.name = 'Docs Cloud (EU)';

-- Older mistral traffic so Model Management Last Used shows a dated row
-- (date + relative age), not only Never / Today.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_forwarding, time_at_first_token, timestamp_response,
    was_cold_start, queue_depth_at_enqueue, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents
)
SELECT
    'docs-role-mistral-lu-' || g.n,
    k.id, m.id, p.id, 'success',
    now() - interval '2 days' - (g.n || ' hours')::interval,
    now() - interval '2 days' - (g.n || ' hours')::interval + interval '1 second',
    now() - interval '2 days' - (g.n || ' hours')::interval + interval '1.2 seconds',
    now() - interval '2 days' - (g.n || ' hours')::interval + interval '2 seconds',
    false, 0, k.user_id, k.team_id, 'docs-role-screenshots',
    true, true, 80000
FROM generate_series(1, 3) AS g(n)
JOIN api_keys k ON k.name = 'docs-role-tobias.wasner-key'
JOIN models m ON m.name = 'mistral-small-3.2-24b'
JOIN providers p ON p.name = 'Docs Cloud (EU)';

-- Usage on the model this seed retires: spread across the last ten days so
-- the statistics page's default window shows a deleted-model entry.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_forwarding, time_at_first_token, timestamp_response,
    was_cold_start, queue_depth_at_enqueue, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents
)
SELECT
    'docs-role-retired-' || g.n,
    k.id, m.id, p.id, 'success',
    date_trunc('day', now()) - ((g.n % 10) || ' days')::interval - ((g.n % 12) || ' hours')::interval,
    date_trunc('day', now()) - ((g.n % 10) || ' days')::interval - ((g.n % 12) || ' hours')::interval + interval '1 second',
    date_trunc('day', now()) - ((g.n % 10) || ' days')::interval - ((g.n % 12) || ' hours')::interval + interval '1.2 seconds',
    date_trunc('day', now()) - ((g.n % 10) || ' days')::interval - ((g.n % 12) || ' hours')::interval + interval '2 seconds',
    (g.n % 12 = 0),
    0,
    k.user_id,
    k.team_id,
    'docs-role-screenshots',
    true,
    true,
    60000 + (g.n * 9000)
FROM generate_series(1, 12) AS g(n)
JOIN api_keys k ON k.name = 'docs-role-tobias.wasner-key'
JOIN models m ON m.name = 'gpt-4o-mini'
             AND m.description LIKE '%[docs-role-screenshots]'
JOIN providers p ON p.name = 'Docs Local Worker';

-- An older failed request for the Error filter and the expanded error message.
INSERT INTO log_entry (
    request_id, model_id, provider_id, result_status, error_message,
    timestamp_request, timestamp_forwarding, timestamp_response, environment
)
SELECT 'docs-role-request-error', m.id, p.id, 'error',
       E'The worker closed the connection before returning a response.\nThe request was forwarded successfully, but the inference stream ended before the first token.',
       now() - interval '1 hour', now() - interval '1 hour' + interval '200 milliseconds',
       now() - interval '1 hour' + interval '2 seconds', 'docs-role-screenshots'
FROM models m
JOIN providers p ON p.name = 'Docs Local Worker'
WHERE m.name = 'llama-3.1-8b-instruct';

-- The newest queued sample shows the source badge next to its usual state.
-- It has no user, team, or API key.
INSERT INTO log_entry (
    request_id, model_id, provider_id, timestamp_request, environment, benchmark_job_id
)
SELECT 'docs-role-zz-benchmark-request', m.id, p.id, now(), 'docs-role-screenshots', 1
FROM models m
JOIN providers p ON p.name = 'Docs Local Worker'
WHERE m.name = 'llama-3.1-8b-instruct';

-- Retire the demo model. The BEFORE DELETE trigger stamps the model name onto
-- every usage row before the foreign key nulls the id, so the statistics
-- page keeps showing the usage under the model's former name — flagged
-- deleted. The marker (not just the name, and not just a missing provider
-- link, which the schema does not guarantee) scopes the delete to the row
-- this seed run created, so a real model of the same name on a shared
-- development database is never removed.
DELETE FROM models m
WHERE m.name = 'gpt-4o-mini'
  AND m.description LIKE '%[docs-role-screenshots]';

-- The usage token types are created on first use by real traffic, so a fresh
-- database does not have them yet: without them the request feed shows no
-- token line and the Tokens card on Statistics stays at 0.
INSERT INTO token_types (name)
VALUES ('prompt_tokens'), ('completion_tokens'), ('total_tokens')
ON CONFLICT (name) DO NOTHING;

INSERT INTO usage_tokens (type_id, log_entry_id, token_count)
SELECT tt.id, le.id,
       CASE WHEN tt.name = 'total_tokens' THEN 2 * (350 + (le.id % 200)) ELSE 350 + (le.id % 200) END
FROM log_entry le
JOIN token_types tt ON tt.name IN ('prompt_tokens', 'completion_tokens', 'total_tokens', 'billed_output_text')
WHERE le.environment = 'docs-role-screenshots'
  AND NOT EXISTS (
      SELECT 1 FROM usage_tokens ut
      WHERE ut.log_entry_id = le.id AND ut.type_id = tt.id
  );

-- Batches: one running, one finished.
-- Illustrative settled history for the App Admin's estimate preview.
INSERT INTO log_entry (
    request_id, api_key_id, model_id, provider_id, result_status,
    timestamp_request, timestamp_response, user_id, team_id, environment,
    rate_limit_admitted, cost_finalized, settled_cost_micro_cents, service_tier
)
SELECT CASE WHEN mode.tier = 'batch' THEN 'batch-' ELSE '' END || 'docs-estimate-' || g.n,
       k.id, m.id, p.id, 'success',
       now() - interval '2 days', now() - interval '2 days' + interval '1 second',
       k.user_id, k.team_id, 'docs-role-screenshots', true, true, mode.cost, mode.tier
FROM (VALUES ('batch', 3600000), ('default', 7200000)) AS mode(tier, cost)
CROSS JOIN generate_series(1, 3) AS g(n)
JOIN api_keys k ON k.name = 'docs-role-alexandra.szuminska-key'
JOIN models m ON m.name = 'llama-3.1-8b-instruct'
JOIN providers p ON p.name = 'Docs Cloud (EU)';

INSERT INTO batch_objects (
    kind, upstream_id, execution, api_key_id, team_id, user_id, status,
    endpoint, total_requests, completed_requests, failed_requests,
    created_at, updated_at, started_at, finished_at, settled_at
)
SELECT
    'batch', 'batch_docs_in_progress', 'logos',
    k.id, k.team_id, k.user_id, 'in_progress',
    '/v1/chat/completions', 200, 137, 0,
    now() - interval '15 minutes', now(), now() - interval '14 minutes', NULL, NULL
FROM api_keys k
WHERE k.name = 'docs-role-tobias.wasner-key'
  AND NOT EXISTS (SELECT 1 FROM batch_objects WHERE upstream_id = 'batch_docs_in_progress');

INSERT INTO batch_objects (
    kind, upstream_id, execution, api_key_id, team_id, user_id, status,
    endpoint, total_requests, completed_requests, failed_requests,
    created_at, updated_at, started_at, finished_at, settled_at, output_file_id
)
SELECT
    'batch', 'batch_docs_completed', 'logos',
    k.id, k.team_id, k.user_id, 'completed',
    '/v1/chat/completions', 50, 50, 0,
    now() - interval '2 days', now() - interval '2 days',
    now() - interval '2 days', now() - interval '2 days' + interval '20 minutes',
    now() - interval '2 days' + interval '20 minutes',
    'file_docs_completed_out'
FROM api_keys k
WHERE k.name = 'docs-role-tobias.wasner-key'
  AND NOT EXISTS (SELECT 1 FROM batch_objects WHERE upstream_id = 'batch_docs_completed');

-- Agent sessions page content (no agent stack required).
INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by)
SELECT v.name, 'main', 'docs-role-vol-' || v.suffix, 'docs-role-screenshots'
FROM (VALUES
    ('edutelligence', 'edu'),
    ('logos-ui', 'ui')
) AS v(name, suffix)
WHERE NOT EXISTS (SELECT 1 FROM agent_workspaces w WHERE w.name = v.name);

UPDATE agent_controls
SET mode = 'running',
    mode_reason = 'docs-role-screenshots',
    max_parallel = 4,
    updated_by = 'docs-role-screenshots',
    updated_at = now()
WHERE id = 1;

INSERT INTO agent_sessions (
    workspace_id, task, model, status,
    open_pull_request, created_by, created_at, started_at, finished_at,
    tokens_in, tokens_out, cost_usd, memory_mb
)
SELECT w.id, s.task, 'qwen-2.5-72b-instruct', s.status,
       true, 'docs-role-screenshots',
       now() - s.created_ago,
       CASE WHEN s.status = 'queued' THEN NULL ELSE now() - s.started_ago END,
       CASE WHEN s.status IN ('succeeded', 'failed') THEN now() - s.finished_ago ELSE NULL END,
       s.tin, s.tout, s.cost, CASE WHEN s.status = 'running' THEN 2048 END
FROM agent_workspaces w
JOIN (VALUES
    ('edutelligence', 'queued',
     'Investigate the statistics WebSocket reconnect loop on the requests tab',
     interval '10 minutes', interval '10 minutes', interval '0', 0, 0, 0::numeric),
    ('edutelligence', 'running',
     'Fix the flaky login spec in the e2e suite — it times out on slow runners',
     interval '2 hours', interval '1 hour 47 minutes', interval '0', 12000, 4000, 0.42),
    ('edutelligence', 'succeeded',
     'Add pagination to the request log export endpoint',
     interval '1 day', interval '1 day', interval '22 hours', 18000, 6000, 0.55),
    ('logos-ui', 'failed',
     'Remove the duplicated theme tokens from the data table component',
     interval '3 days', interval '3 days', interval '2 days 23 hours', 5000, 1200, 0.11)
) AS s(workspace_name, status, task, created_ago, started_ago, finished_ago, tin, tout, cost)
  ON s.workspace_name = w.name
WHERE NOT EXISTS (
    SELECT 1 FROM agent_sessions a
    WHERE a.created_by = 'docs-role-screenshots' AND a.task = s.task
);

-- Illustrative parent estimate and one child on the running documentation session.
UPDATE agent_sessions SET subagent_count = 1, progress_percent = 40,
    progress_active_s = 1200, progress_reported_at = now() - interval '2 minutes',
    active_seconds = 1200, active_since = now() - interval '2 minutes'
WHERE created_by = 'docs-role-screenshots' AND status = 'running';

-- Team → Repositories / Workflows tabs (role-guide PNGs).
INSERT INTO team_repositories (team_id, repo_url, repo_slug, branch, paths)
SELECT t.id,
       'https://github.com/LogosOSS/Logos.git',
       'LogosOSS/Logos',
       'main',
       '["logos-agent/app"]'::jsonb
FROM teams t
WHERE t.name = 'Logos'
  AND NOT EXISTS (
      SELECT 1 FROM team_repositories tr
      WHERE tr.team_id = t.id AND tr.repo_slug = 'LogosOSS/Logos'
  );

-- Fictional application link for the coding-agent editor. No GitHub work runs here.
-- The agent sandbox permissions fill the Logos Admin fields of the editor.
INSERT INTO team_repositories (
    team_id, repo_url, repo_slug, branch, paths,
    agent_enabled, automatic_workflow_analysis, verification_command, agent_instructions,
    agent_egress_hosts, agent_may_comment
)
SELECT t.id, 'https://github.com/docs-example/sample-app.git', 'docs-example/sample-app',
       'develop', '["src"]'::jsonb, TRUE, FALSE, 'make check && make build',
       'Use the project Makefile. Keep API behavior compatible.',
       '["github.com", "*.githubusercontent.com"]'::jsonb, TRUE
FROM teams t
WHERE t.name = 'Logos'
ON CONFLICT (team_id, repo_slug) DO UPDATE SET
    branch = EXCLUDED.branch,
    paths = EXCLUDED.paths,
    agent_enabled = EXCLUDED.agent_enabled,
    automatic_workflow_analysis = EXCLUDED.automatic_workflow_analysis,
    verification_command = EXCLUDED.verification_command,
    agent_instructions = EXCLUDED.agent_instructions,
    agent_egress_hosts = EXCLUDED.agent_egress_hosts,
    agent_may_comment = EXCLUDED.agent_may_comment;

-- A finished session on the linked repository: the Agents page shows its repository.
INSERT INTO agent_workspaces (name, base_branch, volume_name, created_by)
SELECT 'sample-app', 'develop', 'docs-role-vol-sample', 'docs-role-screenshots'
WHERE NOT EXISTS (SELECT 1 FROM agent_workspaces w WHERE w.name = 'sample-app');

INSERT INTO agent_sessions (
    workspace_id, task, model, status,
    open_pull_request, created_by, created_at, started_at, finished_at,
    tokens_in, tokens_out, cost_usd, memory_mb, memory_peak_bytes,
    repo_url, repo_slug, team_repository_id, verification_command, repo_base_branch,
    trigger_kind, trigger_ref, trigger_title
)
SELECT w.id, 'Add input validation to the signup form', 'qwen-2.5-72b-instruct', 'succeeded',
       true, 'docs-role-screenshots',
       now() - interval '5 hours', now() - interval '5 hours', now() - interval '4 hours',
       9000, 2500, 0.24, 2048, 1460::bigint * 1048576,
       tr.repo_url, tr.repo_slug, tr.id, tr.verification_command, tr.branch,
       -- An assigned issue of the fictional repository: the card leads with it.
       'issue', 'issue-42', 'Signup form accepts an empty email address'
FROM agent_workspaces w
JOIN teams t ON t.name = 'Logos'
JOIN team_repositories tr ON tr.team_id = t.id AND tr.repo_slug = 'docs-example/sample-app'
WHERE w.name = 'sample-app'
  AND NOT EXISTS (
      SELECT 1 FROM agent_sessions a
      WHERE a.created_by = 'docs-role-screenshots' AND a.task = 'Add input validation to the signup form'
  );

INSERT INTO ai_workflow_analyses (
    team_id, team_repository_id, commit_sha, status, source, finished_at
)
SELECT t.id, tr.id, 'abc123docsrolescreenshots', 'succeeded', 'agent',
       now() - interval '5 minutes'
FROM teams t
JOIN team_repositories tr
  ON tr.team_id = t.id AND tr.repo_slug = 'LogosOSS/Logos'
WHERE t.name = 'Logos'
  AND NOT EXISTS (
      SELECT 1 FROM ai_workflow_analyses a
      WHERE a.commit_sha = 'abc123docsrolescreenshots'
  );

INSERT INTO ai_workflows (analysis_id, name, trigger_summary, diagram_mermaid, sort_order)
SELECT a.id,
       'Agent session finalize',
       'HTTP / agent session completion',
       $mm$flowchart TD
  A[Session succeeds] --> B{no_push?}
  B -->|yes| C[Skip remote push]
  B -->|no| F[Finalize + open PR]
  C --> D[Agent helper work]
  F --> D
  D --> E[Team detail load]
  E --> G[Seed documentation]$mm$,
       0
FROM ai_workflow_analyses a
WHERE a.commit_sha = 'abc123docsrolescreenshots'
  AND NOT EXISTS (
      SELECT 1 FROM ai_workflows w WHERE w.analysis_id = a.id
  );

INSERT INTO ai_llm_call_recommendations (
    analysis_id, workflow_id, team_id, file_path, start_line, end_line,
    detected_model, recommended_slo, objective_priority, confidence, justification, review_status
)
SELECT a.id, w.id, a.team_id, r.file_path, r.start_line, r.end_line,
       r.detected_model, r.recommended_slo, r.objective_priority::jsonb,
       r.confidence, r.justification, 'pending'
FROM ai_workflow_analyses a
JOIN ai_workflows w ON w.analysis_id = a.id
JOIN (VALUES
    ('logos-agent/app/sessions.py', 1483, 1483, 'qwen-2.5-72b-instruct',
     'ux-high-prio', '["quality","latency","price"]', 0.72,
     'Async agent helper work — user is not blocked on the response.'),
    ('logos-ui/src/app/features/team-detail/team-detail.ts', 115, 115, 'claude-opus',
     'ux-critical', '["latency","quality","price"]', 0.81,
     'Interactive team detail load awaited by the signed-in owner.'),
    ('docs/seed/role-screenshots.sql', 1, 1, NULL,
     'ux-background', '["price","quality","latency"]', 0.66,
     'Offline seed / batch documentation path.')
) AS r(file_path, start_line, end_line, detected_model, recommended_slo, objective_priority, confidence, justification)
  ON true
WHERE a.commit_sha = 'abc123docsrolescreenshots'
  AND NOT EXISTS (
      SELECT 1 FROM ai_llm_call_recommendations rec
      WHERE rec.analysis_id = a.id AND rec.file_path = r.file_path
  );

-- The analysis before it (yesterday), with the owner's reviews: one that the
-- current analysis proposes again unchanged (kept), one it now proposes
-- differently (pending, shown next to the earlier decision).
INSERT INTO ai_workflow_analyses (
    team_id, team_repository_id, commit_sha, status, source, finished_at
)
SELECT a.team_id, a.team_repository_id, 'abc122docsrolescreenshots', 'succeeded', 'agent',
       now() - interval '1 day'
FROM ai_workflow_analyses a
WHERE a.commit_sha = 'abc123docsrolescreenshots'
  AND NOT EXISTS (
      SELECT 1 FROM ai_workflow_analyses p WHERE p.commit_sha = 'abc122docsrolescreenshots'
  );

INSERT INTO ai_llm_call_recommendations (
    analysis_id, team_id, file_path, start_line, end_line, recommended_slo, objective_priority,
    confidence, justification, review_status, confirmed_slo, confirmed_objective_priority, reviewed_at
)
SELECT p.id, p.team_id, r.file_path, r.line, r.line, r.slo, r.priority::jsonb, 0.7, r.why,
       'accepted', r.slo, r.priority::jsonb, now() - interval '20 hours'
FROM ai_workflow_analyses p
JOIN (VALUES
    ('logos-agent/app/sessions.py', 1480, 'ux-high-prio', '["quality","latency","price"]',
     'Async agent helper work.'),
    ('logos-ui/src/app/features/team-detail/team-detail.ts', 115, 'ux-high-prio',
     '["quality","latency","price"]', 'Team detail load.')
) AS r(file_path, line, slo, priority, why) ON true
WHERE p.commit_sha = 'abc122docsrolescreenshots'
  AND NOT EXISTS (
      SELECT 1 FROM ai_llm_call_recommendations x WHERE x.analysis_id = p.id
  );

UPDATE ai_llm_call_recommendations cur
   SET previous_recommendation_id = prev.id
  FROM ai_llm_call_recommendations prev
  JOIN ai_workflow_analyses pa ON pa.id = prev.analysis_id
 WHERE pa.commit_sha = 'abc122docsrolescreenshots'
   AND cur.analysis_id = (SELECT id FROM ai_workflow_analyses WHERE commit_sha = 'abc123docsrolescreenshots')
   AND cur.file_path = prev.file_path;

-- Same proposal as yesterday's accepted one: the review carries over.
UPDATE ai_llm_call_recommendations cur
   SET review_status = prev.review_status,
       review_carried_over = TRUE,
       confirmed_slo = prev.confirmed_slo,
       confirmed_objective_priority = prev.confirmed_objective_priority,
       reviewed_at = prev.reviewed_at
  FROM ai_llm_call_recommendations prev
 WHERE cur.previous_recommendation_id = prev.id
   AND cur.recommended_slo = prev.confirmed_slo
   AND cur.objective_priority = prev.confirmed_objective_priority;

-- One step per LLM call of the current analysis, linked to its recommendation. The step of the
-- carried-over review keeps the confirmed SLO, so the Workflows tab shows one confirmed step (its
-- tag resolves requests to a queue tier) and two pending ones. The steps go away with their workflow.
INSERT INTO ai_workflow_steps (workflow_id, team_id, name, sort_order, tag, recommended_slo, node_id)
SELECT w.id, a.team_id, s.name, s.sort_order, s.tag, s.slo, s.node_id
FROM ai_workflow_analyses a
JOIN ai_workflows w ON w.analysis_id = a.id
JOIN (VALUES
    ('Agent helper work', 0, 'docs-agent-helper-work', 'ux-high-prio', 'D'),
    ('Team detail load', 1, 'docs-team-detail-load', 'ux-critical', 'E'),
    ('Seed documentation', 2, 'docs-seed-documentation', 'ux-background', 'G')
) AS s(name, sort_order, tag, slo, node_id) ON true
WHERE a.commit_sha = 'abc123docsrolescreenshots'
  AND NOT EXISTS (
      SELECT 1 FROM ai_workflow_steps x WHERE x.workflow_id = w.id AND x.name = s.name
  );

UPDATE ai_llm_call_recommendations rec
   SET step_id = st.id
  FROM ai_workflow_steps st
  JOIN (VALUES
    ('logos-agent/app/sessions.py', 'Agent helper work'),
    ('logos-ui/src/app/features/team-detail/team-detail.ts', 'Team detail load'),
    ('docs/seed/role-screenshots.sql', 'Seed documentation')
  ) AS m(file_path, step_name) ON m.step_name = st.name
 WHERE rec.workflow_id = st.workflow_id
   AND rec.file_path = m.file_path
   AND rec.analysis_id = (SELECT id FROM ai_workflow_analyses WHERE commit_sha = 'abc123docsrolescreenshots');

UPDATE ai_workflow_steps st
   SET confirmed_slo = rec.confirmed_slo
  FROM ai_llm_call_recommendations rec
 WHERE rec.step_id = st.id
   AND rec.confirmed_slo IS NOT NULL;

-- Illustrative measurements for the isolated documentation database, not GPU results.
INSERT INTO nightly_benchmarks(model_provider_id, enabled, status, last_run_date, report)
SELECT mp.id, true, CASE WHEN m.name = 'llama-3.1-8b-instruct' THEN 'completed' ELSE 'scheduled' END,
       CASE WHEN m.name = 'llama-3.1-8b-instruct' THEN CURRENT_DATE END,
       CASE WHEN m.name = 'llama-3.1-8b-instruct' THEN '[{"status":"success"}]'::jsonb ELSE '[]'::jsonb END
FROM model_provider mp JOIN models m ON m.id = mp.model_id JOIN providers p ON p.id = mp.provider_id
WHERE p.name = 'Docs Local Worker'
ON CONFLICT (model_provider_id) DO UPDATE SET enabled = EXCLUDED.enabled, status = EXCLUDED.status,
last_run_date = EXCLUDED.last_run_date, report = EXCLUDED.report;

WITH baseline AS (
  INSERT INTO model_provider_benchmarks(model_provider_id, configuration, dataset, sample_size, metrics, recorded_at)
  SELECT mp.id, jsonb_build_object('tool', 'guidellm', 'metadata', jsonb_build_object('purpose', 'docs-role-screenshots'),
    'measurement', jsonb_build_object('started_at', (CURRENT_DATE + time '05:00:00') AT TIME ZONE 'Europe/Berlin', 'ended_at', (CURRENT_DATE + time '05:04:00') AT TIME ZONE 'Europe/Berlin'),
    'serving', jsonb_build_object('max_num_seqs', 16, 'max_num_batched_tokens', 4096)),
    'openai/gsm8k', 50,
    '{"request_totals":{"total":50,"successful":50,"errored":0,"incomplete":0},"output_tokens_per_second":{"successful":{"mean":42,"percentiles":{"p50":42,"p95":44,"p99":45}}}}'::jsonb,
    (CURRENT_DATE + time '05:04:00') AT TIME ZONE 'Europe/Berlin'
  FROM model_provider mp JOIN models m ON m.id = mp.model_id JOIN providers p ON p.id = mp.provider_id
  WHERE p.name = 'Docs Local Worker' AND m.name = 'llama-3.1-8b-instruct'
  RETURNING id, model_provider_id
), variant AS (
  INSERT INTO model_provider_benchmarks(model_provider_id, configuration, dataset, sample_size, metrics, recorded_at)
  SELECT model_provider_id, jsonb_build_object('tool', 'guidellm', 'metadata', jsonb_build_object('purpose', 'docs-role-screenshots'),
    'measurement', jsonb_build_object('started_at', (CURRENT_DATE + time '05:06:00') AT TIME ZONE 'Europe/Berlin', 'ended_at', (CURRENT_DATE + time '05:09:30') AT TIME ZONE 'Europe/Berlin'),
    'serving', jsonb_build_object('max_num_seqs',20,'max_num_batched_tokens',4096),
    'nightly', jsonb_build_object('baseline_id', id, 'original', jsonb_build_object('max_num_seqs',16), 'parameters', jsonb_build_object('max_num_seqs',20))),
    'openai/gsm8k', 50,
    '{"request_totals":{"total":50,"successful":50,"errored":0,"incomplete":0},"output_tokens_per_second":{"successful":{"mean":48,"percentiles":{"p50":48,"p95":50,"p99":51}}}}'::jsonb,
    (CURRENT_DATE + time '05:09:30') AT TIME ZONE 'Europe/Berlin' FROM baseline RETURNING id
)
SELECT count(*) FROM variant;
UPDATE model_provider_benchmarks SET configuration = configuration || jsonb_build_object('nightly',jsonb_build_object('baseline_id',id))
WHERE configuration->'metadata'->>'purpose' = 'docs-role-screenshots' AND NOT configuration ? 'nightly';

-- A fixed workload and three illustrative nights for the progress chart.
UPDATE model_provider_benchmarks SET configuration = configuration || jsonb_build_object(
  'metadata', configuration->'metadata' || '{"guidellm_version":"0.7.2"}'::jsonb,
  'serving', configuration->'serving' || '{"tensor_parallel_size":1,"pipeline_parallel_size":1}'::jsonb,
  'scenario', '{"spec":{"data":[{"load_kwargs":{"name":"main","split":"test"}}],"seed":{"value":42},"data_column_mapper":{"column_mappings":{"text_column":"question"}},"backend":{"stream":true,"request_format":"/v1/chat/completions","extras":{"body":{"max_tokens":512}}}}}'::jsonb,
  'benchmark', '{"profile":{"kind":"concurrent"},"strategy":{"max_concurrency":4,"worker_count":4}}'::jsonb
) WHERE configuration->'metadata'->>'purpose' = 'docs-role-screenshots';

WITH history AS (
  INSERT INTO model_provider_benchmarks(model_provider_id, configuration, dataset, sample_size, metrics, recorded_at)
  SELECT b.model_provider_id, b.configuration || jsonb_build_object(
    'measurement', jsonb_build_object('started_at', ((CURRENT_DATE - days) + time '05:00:00') AT TIME ZONE 'Europe/Berlin',
      'ended_at', ((CURRENT_DATE - days) + time '05:04:00') AT TIME ZONE 'Europe/Berlin')),
    b.dataset, b.sample_size, b.metrics, ((CURRENT_DATE - days) + time '05:04:00') AT TIME ZONE 'Europe/Berlin'
  FROM model_provider_benchmarks b CROSS JOIN (VALUES (1), (2)) AS previous(days)
  WHERE b.configuration->'metadata'->>'purpose' = 'docs-role-screenshots'
    AND (b.configuration->'nightly'->>'baseline_id')::integer = b.id
  RETURNING *
)
INSERT INTO model_provider_benchmarks(model_provider_id, configuration, dataset, sample_size, metrics, recorded_at)
SELECT h.model_provider_id, v.configuration || jsonb_build_object(
    'nightly', v.configuration->'nightly' || jsonb_build_object('baseline_id', h.id),
    'measurement', jsonb_build_object('started_at', h.recorded_at + interval '2 minutes', 'ended_at', h.recorded_at + interval '6 minutes')),
  h.dataset, h.sample_size,
  jsonb_set(v.metrics, '{output_tokens_per_second,successful,mean}',
    to_jsonb(CASE WHEN h.recorded_at::date = CURRENT_DATE - 1 THEN 46 ELSE 44 END)),
  h.recorded_at + interval '6 minutes'
FROM history h JOIN model_provider_benchmarks v ON v.model_provider_id = h.model_provider_id
WHERE v.configuration->'metadata'->>'purpose' = 'docs-role-screenshots'
  AND v.configuration->'nightly' ? 'parameters';

UPDATE model_provider_benchmarks SET configuration = jsonb_set(configuration, '{nightly,baseline_id}', to_jsonb(id))
WHERE configuration->'metadata'->>'purpose' = 'docs-role-screenshots' AND NOT configuration->'nightly' ? 'parameters';

-- Two further single-parameter trials illustrate the categorical comparison charts.
INSERT INTO model_provider_benchmarks(model_provider_id, configuration, dataset, sample_size, metrics, recorded_at)
SELECT b.model_provider_id, b.configuration || jsonb_build_object(
  'serving', b.configuration->'serving' || '{"enable_prefix_caching":true,"speculative_config":""}'::jsonb || trial.parameters,
  'nightly', jsonb_build_object('baseline_id', b.id,
    'original', b.configuration->'serving' || '{"enable_prefix_caching":true,"speculative_config":""}'::jsonb,
    'parameters', trial.parameters),
  'measurement', jsonb_build_object('started_at', b.recorded_at + trial.offset_time - interval '3 minutes',
    'ended_at', b.recorded_at + trial.offset_time)),
  b.dataset, b.sample_size, jsonb_set(b.metrics - 'aggregate_output_tokens_per_second',
    '{output_tokens_per_second,successful,mean}', to_jsonb(trial.rate)),
  b.recorded_at + trial.offset_time
FROM model_provider_benchmarks b
CROSS JOIN (VALUES
  ('{"enable_prefix_caching":false}'::jsonb, interval '10 minutes', 40),
  (jsonb_build_object('speculative_config',
    '{"method":"ngram","num_speculative_tokens":3,"prompt_lookup_min":2,"prompt_lookup_max":5}'::text),
    interval '14 minutes', 45)
) AS trial(parameters, offset_time, rate)
WHERE b.configuration->'metadata'->>'purpose' = 'docs-role-screenshots'
  AND NOT b.configuration->'nightly' ? 'parameters' AND b.recorded_at::date = CURRENT_DATE;

-- ---------------------------------------------------------------------------
-- Node models and node settings of the documentation worker (Providers page).
-- Illustrative measurements, not GPU results. The provider rows are wiped and
-- re-created above, so these tables start empty here (foreign keys cascade).
-- llama: calibrated at two sizes and configured; qwen: calibrated, not
-- configured; mistral: not calibrated.
-- ---------------------------------------------------------------------------
INSERT INTO model_calibrations (model_name, calibration_key_hash, profile, source_provider_id, calibrated_at)
SELECT v.name, 'docs-key-' || v.name, v.profile::jsonb, (SELECT id FROM providers WHERE name = 'Docs Local Worker'),
       now() - interval '3 days'
FROM (VALUES
  ('llama-3.1-8b-instruct',
   '{"tensor_parallel_size":1,"base_residency_mb":16200,"loaded_vram_mb":16050,"calibrated_kv_mb":4096,"min_kv_cache_mb":1024,"max_kv_cache_mb":8192,"max_context_length":131072,"cold_load_time_s":48.2,"wake_from_sleep_time_s":2.1,"enforce_eager_at_calibration":true,"kv_cache_to_max_model_len_pairs":[{"kv_mb":1024,"max_model_len":8192},{"kv_mb":4096,"max_model_len":32768},{"kv_mb":8192,"max_model_len":65536}],"calibrations_by_tp":[{"tp":1,"base_residency_mb":16200,"loaded_vram_mb":16050,"calibrated_kv_mb":4096,"min_kv_cache_mb":1024,"max_kv_cache_mb":8192,"kv_cache_to_max_model_len_pairs":[{"kv_mb":1024,"max_model_len":8192},{"kv_mb":4096,"max_model_len":32768},{"kv_mb":8192,"max_model_len":65536}],"cold_load_time_s":48.2,"wake_from_sleep_time_s":2.1,"enforce_eager":true},{"tp":2,"base_residency_mb":8300,"loaded_vram_mb":8150,"calibrated_kv_mb":4096,"min_kv_cache_mb":1024,"max_kv_cache_mb":16384,"kv_cache_to_max_model_len_pairs":[{"kv_mb":1024,"max_model_len":16384},{"kv_mb":8192,"max_model_len":65536},{"kv_mb":16384,"max_model_len":131072}],"cold_load_time_s":61.4,"wake_from_sleep_time_s":2.6,"enforce_eager":true}]}'),
  ('qwen-2.5-72b-instruct',
   '{"tensor_parallel_size":2,"base_residency_mb":38400,"loaded_vram_mb":38100,"calibrated_kv_mb":4096,"min_kv_cache_mb":1024,"max_kv_cache_mb":4096,"max_context_length":32768,"cold_load_time_s":142.0,"wake_from_sleep_time_s":6.4,"enforce_eager_at_calibration":true,"kv_cache_to_max_model_len_pairs":[{"kv_mb":1024,"max_model_len":6144},{"kv_mb":4096,"max_model_len":24576}]}')
) AS v(name, profile);

INSERT INTO model_profiles (provider_id, model_name, profile, calibration_id, calibration_key_hash, sync_revision)
SELECT (SELECT id FROM providers WHERE name = 'Docs Local Worker'), c.model_name,
       c.profile || '{"residency_source":"calibrated","engine":"vllm"}'::jsonb, c.id, c.calibration_key_hash, 1
FROM model_calibrations c
WHERE c.source_provider_id = (SELECT id FROM providers WHERE name = 'Docs Local Worker');

INSERT INTO node_config_state (provider_id, config_revision, yaml_imported_at)
VALUES ((SELECT id FROM providers WHERE name = 'Docs Local Worker'), 3, now());

INSERT INTO node_model_config (provider_id, model_name, position, capability, overrides, source)
SELECT (SELECT id FROM providers WHERE name = 'Docs Local Worker'), v.name, v.position, v.capability::jsonb,
       v.overrides::jsonb, 'ui'
FROM (VALUES
  ('llama-3.1-8b-instruct', 0, '{"tensor_parallel_size":1,"kv_cache_memory_bytes":"4G","min_context_fraction":1}',
   '{"max_model_len":32768,"max_num_seqs":20,"enable_prefix_caching":true}'),
  ('mistral-small-3.2-24b', 1, '{}', '{"quantization":"awq"}')
) AS v(name, position, capability, overrides);

INSERT INTO node_settings (provider_id, settings, settings_revision, yaml_imported_at)
VALUES ((SELECT id FROM providers WHERE name = 'Docs Local Worker'),
        '{"gpu_devices":"all","global_extra_args":["--safetensors-load-strategy=prefetch"],"gpu_poll_interval":5}'::jsonb,
        2, now());

-- Model requests shown in the role guide. Both the repository name and the terms are examples.
INSERT INTO requested_models (name, is_gated, license_id, license_text, license_fetched_date,
                              use_policy_file, use_policy_text, use_policy_fetched_date)
VALUES ('logos-docs/example-chat', true, 'example-license', 'Example agreement for the documentation model.',
        now(), 'USE_POLICY.md', 'Example use policy for the documentation model.', now())
ON CONFLICT (lower(name)) DO NOTHING;

INSERT INTO requested_model_votes (requested_model_id, user_id)
SELECT m.id, u.id FROM requested_models m CROSS JOIN users u
WHERE m.name = 'logos-docs/example-chat' AND u.username = 'alexandra.szuminska'
ON CONFLICT (requested_model_id, user_id) DO NOTHING;

-- The models the "Logos" team asked for first, shown in the **Model requests**
-- section of its Models tab. Under the default
-- REQUIRE_LOGOS_ADMIN_LICENSE_APPROVAL the Logos admin's acceptance precedes
-- the team's: one model is ready for the team to accept, the other is already
-- accepted.
INSERT INTO requested_models (name, is_gated, first_requesting_team,
                              license_id, license_text, license_fetched_date,
                              use_policy_file, use_policy_text, use_policy_fetched_date)
SELECT 'logos-docs/example-vision', false, t.id,
       'example-license', 'Example agreement for the vision model.', now(),
       'USE_POLICY.md', 'Example use policy for the vision model.', now()
FROM teams t WHERE t.name = 'Logos'
ON CONFLICT (lower(name)) DO NOTHING;

INSERT INTO requested_models (name, is_gated, first_requesting_team,
                              license_id, license_text, license_fetched_date,
                              use_policy_file, use_policy_text, use_policy_fetched_date)
SELECT 'logos-docs/example-audio', false, t.id,
       'example-license', 'Example agreement for the audio model.', now(),
       'USE_POLICY.md', 'Example use policy for the audio model.', now()
FROM teams t WHERE t.name = 'Logos'
ON CONFLICT (lower(name)) DO NOTHING;

-- The app admin's team requested both; the vote shows in the Votes column.
INSERT INTO requested_model_votes (requested_model_id, user_id)
SELECT m.id, u.id FROM requested_models m CROSS JOIN users u
WHERE m.name IN ('logos-docs/example-vision', 'logos-docs/example-audio')
  AND u.username = 'alexandra.szuminska'
ON CONFLICT (requested_model_id, user_id) DO NOTHING;

-- The Logos admin accepted both licenses (the global, team_id NULL rows) so the
-- team's app admin can accept them.
INSERT INTO model_license_approvals (requested_model_id, team_id, user_id, approved_at)
SELECT m.id, NULL, u.id, now()
FROM requested_models m CROSS JOIN users u
WHERE m.name IN ('logos-docs/example-vision', 'logos-docs/example-audio')
  AND u.username = 'tobias.wasner'
  AND NOT EXISTS (
      SELECT 1 FROM model_license_approvals a
      WHERE a.requested_model_id = m.id AND a.team_id IS NULL)
;

-- The team already accepted the audio model's license (the check in the table).
INSERT INTO model_license_approvals (requested_model_id, team_id, user_id, approved_at)
SELECT m.id, t.id, u.id, now()
FROM requested_models m
CROSS JOIN teams t
CROSS JOIN users u
WHERE m.name = 'logos-docs/example-audio'
  AND t.name = 'Logos'
  AND u.username = 'alexandra.szuminska'
  AND NOT EXISTS (
      SELECT 1 FROM model_license_approvals a
      WHERE a.requested_model_id = m.id AND a.team_id = t.id)
;

COMMIT;

SELECT 'docs role-screenshots seed applied' AS status,
       (SELECT count(*) FROM models WHERE name IN (
            'llama-3.1-8b-instruct', 'qwen-2.5-72b-instruct', 'mistral-small-3.2-24b'
       )) AS models,
       (SELECT count(*) FROM log_entry WHERE environment = 'docs-role-screenshots') AS log_entries,
       (SELECT count(*) FROM log_entry
        WHERE environment = 'docs-role-screenshots'
          AND model_id IS NULL AND model_name = 'gpt-4o-mini') AS deleted_model_entries,
       (SELECT count(*) FROM batch_objects WHERE upstream_id LIKE 'batch_docs_%') AS batches,
       (SELECT count(*) FROM agent_sessions WHERE created_by = 'docs-role-screenshots') AS agent_sessions,
       (SELECT count(*) FROM team_repositories tr
        JOIN teams t ON t.id = tr.team_id
        WHERE t.name = 'Logos' AND tr.repo_slug = 'LogosOSS/Logos') AS team_repos,
       (SELECT count(*) FROM ai_workflow_analyses
        WHERE commit_sha = 'abc123docsrolescreenshots') AS ai_analyses,
       (SELECT count(*) FROM ai_llm_call_recommendations
        WHERE analysis_id IN (
            SELECT id FROM ai_workflow_analyses
            WHERE commit_sha = 'abc123docsrolescreenshots'
        )) AS ai_recommendations;
