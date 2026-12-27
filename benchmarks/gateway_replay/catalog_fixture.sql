-- Expand the profile database between benchmark runs. The only original rows used
-- as grant targets are the seven fixture providers. All new model deployments,
-- prices and team/key grants belong to the synthetic background catalog.
\set ON_ERROR_STOP on
BEGIN ISOLATION LEVEL REPEATABLE READ;
SET LOCAL statement_timeout='20s';
SET LOCAL lock_timeout='2s';
DO $$
BEGIN
    IF current_database()<>'logosdb' OR
       (inet_client_addr() IS NOT NULL AND NOT (inet_client_addr()<<='127.0.0.0/8'::inet
                                                OR inet_client_addr()='::1'::inet)) OR
       NOT EXISTS (
         SELECT 1 FROM api_keys k JOIN teams t ON t.id=k.team_id
         WHERE k.id=501 AND k.key_value='lg-bench-gw-0000' AND k.key_type='application'
           AND t.id=501 AND t.name='bench-gw-team' AND k.settings->>'budget_limit_micro_cents'='80000000000'
       ) OR NOT EXISTS (
         SELECT 1 FROM providers WHERE id=501 AND name='bench-cloud-upstream'
           AND base_url='http://127.0.0.1:29100'
       ) OR NOT EXISTS (
         SELECT 1 FROM log_entry WHERE request_id='gw-profile-history-'||to_char(now() AT TIME ZONE 'UTC','YYYY-MM')||'-1'
           AND api_key_id=501
       ) OR (SELECT count(*) FROM allowed_key_model_deployments WHERE api_key_id=501)<>39
    THEN RAISE EXCEPTION 'Expected a local database marked by profiled_fixture.sql'; END IF;
END $$;

CREATE TEMP TABLE observed_routes ON COMMIT DROP AS
SELECT model_id,provider_id FROM allowed_key_model_deployments WHERE api_key_id=501;

-- Default sequences supply primary keys. Every ordering below is deterministic.
INSERT INTO teams(name)
SELECT 'bench-catalog-team-'||lpad(g::text,3,'0')
FROM generate_series(1,37-(SELECT count(*) FROM teams)) g;
INSERT INTO models(name)
SELECT 'bench-catalog-model-'||lpad(g::text,3,'0')
FROM generate_series(1,130-(SELECT count(*) FROM models)) g;

CREATE TEMP TABLE catalog_team ON COMMIT DROP AS
SELECT id, row_number() OVER(ORDER BY id) AS n FROM teams WHERE name LIKE 'bench-catalog-team-%';
CREATE TEMP TABLE catalog_model ON COMMIT DROP AS
SELECT id FROM models WHERE name LIKE 'bench-catalog-model-%';
CREATE TEMP TABLE catalog_provider ON COMMIT DROP AS SELECT DISTINCT provider_id AS id FROM observed_routes;

INSERT INTO api_keys(key_value,name,key_type,team_id,environment,log,settings,is_active,use_custom_permissions)
SELECT 'lg-bench-catalog-'||g,'bench-catalog-key-'||g,'application',t.id,'test','BILLING','{}'::jsonb,true,g%3=0
FROM generate_series(1,170-(SELECT count(*) FROM api_keys)) AS g
JOIN catalog_team t ON t.n=1+((g-1)%(SELECT count(*) FROM catalog_team));

-- Give each background model an initial deployment before assigning second or
-- subsequent providers. Existing model/provider pairs are never modified.
WITH candidates AS (
 SELECT m.id AS model_id,p.id AS provider_id,
        row_number() OVER(PARTITION BY m.id ORDER BY md5('catalog-deployment-1:'||m.id||':'||p.id),p.id) AS slot
 FROM catalog_model m CROSS JOIN catalog_provider p
 WHERE NOT EXISTS (SELECT 1 FROM model_provider mp WHERE mp.model_id=m.id AND mp.provider_id=p.id)
)
INSERT INTO model_provider(model_id,provider_id)
SELECT model_id,provider_id FROM candidates ORDER BY slot,model_id,provider_id
LIMIT (SELECT greatest(0,190-count(*)) FROM model_provider);

WITH candidates AS (
 SELECT t.id AS team_id,p.id AS provider_id,
        row_number() OVER(PARTITION BY t.id ORDER BY md5('catalog-team-1:'||t.id||':'||p.id),p.id) AS slot
 FROM catalog_team t CROSS JOIN catalog_provider p
 WHERE NOT EXISTS (SELECT 1 FROM team_provider_permissions g WHERE g.team_id=t.id AND g.provider_id=p.id)
)
INSERT INTO team_provider_permissions(team_id,provider_id)
SELECT team_id,provider_id FROM candidates ORDER BY slot,team_id,provider_id
LIMIT (SELECT greatest(0,130-count(*)) FROM team_provider_permissions);

WITH allowed AS (
 SELECT DISTINCT t.id AS team_id,m.id AS model_id
 FROM catalog_team t JOIN team_provider_permissions g ON g.team_id=t.id
 JOIN model_provider mp ON mp.provider_id=g.provider_id JOIN catalog_model m ON m.id=mp.model_id
 WHERE NOT EXISTS (SELECT 1 FROM team_model_permissions a WHERE a.team_id=t.id AND a.model_id=m.id)
), candidates AS (
 SELECT *,row_number() OVER(PARTITION BY team_id ORDER BY md5('catalog-team-model-1:'||team_id||':'||model_id),model_id) AS slot
 FROM allowed
)
INSERT INTO team_model_permissions(team_id,model_id)
SELECT team_id,model_id FROM candidates ORDER BY slot,team_id,model_id
LIMIT (SELECT greatest(0,140-count(*)) FROM team_model_permissions);

CREATE TEMP TABLE catalog_key ON COMMIT DROP AS
SELECT k.id FROM api_keys k JOIN catalog_team t ON t.id=k.team_id
WHERE k.name LIKE 'bench-catalog-key-%' AND k.use_custom_permissions;

WITH candidates AS (
 SELECT k.id AS api_key_id,p.id AS provider_id,
        row_number() OVER(PARTITION BY k.id ORDER BY md5('catalog-key-provider-1:'||k.id||':'||p.id),p.id) AS slot
 FROM catalog_key k CROSS JOIN catalog_provider p
 WHERE NOT EXISTS (SELECT 1 FROM api_key_provider_permissions g WHERE g.api_key_id=k.id AND g.provider_id=p.id)
)
INSERT INTO api_key_provider_permissions(api_key_id,provider_id)
SELECT api_key_id,provider_id FROM candidates ORDER BY slot,api_key_id,provider_id
LIMIT (SELECT greatest(0,54-count(*)) FROM api_key_provider_permissions);

WITH allowed AS (
 SELECT DISTINCT k.id AS api_key_id,m.id AS model_id
 FROM catalog_key k JOIN api_key_provider_permissions g ON g.api_key_id=k.id
 JOIN model_provider mp ON mp.provider_id=g.provider_id JOIN catalog_model m ON m.id=mp.model_id
 WHERE NOT EXISTS (SELECT 1 FROM api_key_model_permissions a WHERE a.api_key_id=k.id AND a.model_id=m.id)
), candidates AS (
 SELECT *,row_number() OVER(PARTITION BY api_key_id ORDER BY md5('catalog-key-model-1:'||api_key_id||':'||model_id),model_id) AS slot
 FROM allowed
)
INSERT INTO api_key_model_permissions(api_key_id,model_id)
SELECT api_key_id,model_id FROM candidates ORDER BY slot,api_key_id,model_id
LIMIT (SELECT greatest(0,30-count(*)) FROM api_key_model_permissions);

-- Price rows on unvisited deployments provide realistic price-index cardinality
-- without altering the two catalog rates charged to measured traffic.
WITH candidates AS (
 SELECT mp.model_id,mp.provider_id,t.id AS type_id,t.name,
   row_number() OVER(PARTITION BY mp.model_id,mp.provider_id ORDER BY t.name) AS slot
 FROM catalog_model m JOIN model_provider mp ON mp.model_id=m.id
 CROSS JOIN token_types t
 WHERE t.name IN ('billed_input_uncached','billed_input_cache_read','billed_output_text')
   AND NOT EXISTS (SELECT 1 FROM token_prices p WHERE p.model_id=mp.model_id AND p.provider_id=mp.provider_id AND p.type_id=t.id)
)
INSERT INTO token_prices(model_id,provider_id,type_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT model_id,provider_id,type_id,'token',0,'default','2020-01-01T00:00:00Z'::timestamptz,
  CASE name WHEN 'billed_input_cache_read' THEN 5000 WHEN 'billed_input_uncached' THEN 20000 ELSE 120000 END
FROM candidates ORDER BY slot,model_id,provider_id,type_id
LIMIT (SELECT greatest(0,340-count(*)) FROM token_prices);

CREATE TEMP TABLE catalog_counts(name text,wanted bigint,actual bigint) ON COMMIT DROP;
INSERT INTO catalog_counts VALUES
 ('teams',37,(SELECT count(*) FROM teams)),
 ('providers',7,(SELECT count(*) FROM providers)),
 ('models',130,(SELECT count(*) FROM models)),
 ('model_provider',190,(SELECT count(*) FROM model_provider)),
 ('api_keys',170,(SELECT count(*) FROM api_keys)),
 ('team_model_permissions',140,(SELECT count(*) FROM team_model_permissions)),
 ('team_provider_permissions',130,(SELECT count(*) FROM team_provider_permissions)),
 ('api_key_model_permissions',30,(SELECT count(*) FROM api_key_model_permissions)),
 ('api_key_provider_permissions',54,(SELECT count(*) FROM api_key_provider_permissions)),
 ('token_prices',340,(SELECT count(*) FROM token_prices)),
 ('measured_key_permitted_deployments',39,(SELECT count(*) FROM allowed_key_model_deployments WHERE api_key_id=501));
SELECT name,wanted,actual FROM catalog_counts ORDER BY name;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM catalog_counts WHERE wanted<>actual) OR EXISTS (
      SELECT model_id,provider_id FROM observed_routes EXCEPT
      SELECT model_id,provider_id FROM allowed_key_model_deployments WHERE api_key_id=501
    ) THEN RAISE EXCEPTION 'Unexpected catalog or measured deployment change'; END IF;
END $$;

ANALYZE teams;
ANALYZE models;
ANALYZE providers;
ANALYZE model_provider;
ANALYZE api_keys;
ANALYZE team_model_permissions;
ANALYZE team_provider_permissions;
ANALYZE api_key_model_permissions;
ANALYZE api_key_provider_permissions;
ANALYZE token_prices;
COMMIT;
