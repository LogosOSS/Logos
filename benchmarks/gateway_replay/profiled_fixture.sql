-- Apply to a freshly migrated benchmark database after ../gateway_concurrency/seed.sql,
-- ../gateway_concurrency/seed_budget.sql (25000 rows, 0% unfinalized), and fixture.sql.
-- psql -X -v ON_ERROR_STOP=1 -f profiled_fixture.sql
-- All names, history rows, token quantities, key settings and provider credentials here are synthetic.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL TIME ZONE 'UTC';
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM api_keys k JOIN teams t ON t.id=k.team_id
        WHERE k.id=501 AND k.key_value='lg-bench-gw-0000' AND t.name='bench-gw-team'
    ) OR NOT EXISTS (SELECT 1 FROM model_provider WHERE model_id=503 AND provider_id=503)
      OR NOT EXISTS (SELECT 1 FROM token_prices WHERE model_id=501 AND provider_id=501)
    THEN
        RAISE EXCEPTION 'Expected local gateway fixture, price rows and synthetic key 501';
    END IF;
END $$;

-- The replay's synthetic application keeps the same owner, public key, and inherited team grants.
-- The selected limits exercise both admission stores with headroom for the measured peak.
UPDATE api_keys SET key_type='application', use_custom_permissions=false,
    settings='{"budget_limit_micro_cents":80000000000,"cloud_rpm_limit":5000000,"cloud_tpm_limit":100000000}'::jsonb
WHERE id=501;

-- Fanout by provider matches the request-weighted modes in the aggregate production profile.
-- The two active routes are already attached to provider 501 (cloud) and 503 (local).
CREATE TEMP TABLE profile_provider(id integer PRIMARY KEY, kind text, wanted integer, existing integer)
    ON COMMIT DROP;
INSERT INTO profile_provider VALUES
    (501,'cloud',23,1), (601,'cloud',2,0),
    (503,'logosnode',4,1), (602,'logosnode',4,0), (603,'logosnode',4,0),
    (604,'logosnode',1,0), (605,'logosnode',1,0);

INSERT INTO providers(id,name,provider_type,cloud_provider_type,base_url,privacy_level,auth_name,auth_format)
SELECT id,'bench-profile-provider-'||id,kind::provider_type_enum,
       CASE WHEN kind='cloud' THEN 'openai'::cloud_provider_type_enum END,
       'http://127.0.0.1:29100',
       (CASE WHEN kind='cloud' THEN 'CLOUD_IN_EU_BY_US_PROVIDER' ELSE 'LOCAL' END)::threshold_enum,
       CASE WHEN kind='cloud' THEN 'Authorization' ELSE '' END,
       CASE WHEN kind='cloud' THEN 'Bearer {}' ELSE '' END
FROM profile_provider WHERE existing=0
ON CONFLICT(id) DO NOTHING;

CREATE TEMP TABLE profile_deployment ON COMMIT DROP AS
SELECT 600+row_number() OVER(ORDER BY p.id,slot)::integer AS id, p.id AS provider_id
FROM profile_provider p CROSS JOIN LATERAL generate_series(1,p.wanted-p.existing) AS slot;

INSERT INTO models(id,name)
SELECT id,'bench-profile-model-'||id FROM profile_deployment ON CONFLICT(id) DO NOTHING;
INSERT INTO model_provider(id,provider_id,model_id)
SELECT id,provider_id,id FROM profile_deployment ON CONFLICT(id) DO NOTHING;
INSERT INTO team_model_permissions(team_id,model_id)
SELECT 501,id FROM profile_deployment ON CONFLICT DO NOTHING;
INSERT INTO team_provider_permissions(team_id,provider_id)
SELECT 501,id FROM profile_provider ON CONFLICT DO NOTHING;

-- The rows are priced at 56,000 synthetic micro-cents each: 1,000 prompt and 300 completion tokens.
-- Key 502's separate budget seed remains in the database as background history.
WITH bounds AS (
 SELECT date_trunc('month',now()) AS month_start,now() AS finish
), seed AS (
 SELECT g,b.month_start + (b.finish-b.month_start) * ((g-1)::double precision/170000) AS arrived
 FROM bounds b CROSS JOIN generate_series(1,170000) g
), inserted AS (
 INSERT INTO log_entry(timestamp_request,timestamp_forwarding,timestamp_response,api_key_id,team_id,user_id,
     environment,model_id,provider_id,request_id,result_status,cost_finalized,settled_cost_micro_cents,privacy_level)
 SELECT arrived,arrived+interval '3 milliseconds',arrived+interval '800 milliseconds',
     501,501,501,'test',501,501,'gw-profile-history-'||to_char(arrived,'YYYY-MM')||'-'||g,
     'success',true,56000,'BILLING' FROM seed
 ON CONFLICT(request_id) WHERE request_id IS NOT NULL DO NOTHING RETURNING id
)
INSERT INTO usage_tokens(log_entry_id,type_id,token_count)
SELECT i.id,t.id,CASE t.name WHEN 'prompt_tokens' THEN 1000 ELSE 300 END
FROM inserted i CROSS JOIN token_types t WHERE t.name IN('prompt_tokens','completion_tokens');

DO $$
BEGIN
    IF EXISTS (
        SELECT p.id FROM profile_provider p LEFT JOIN allowed_key_model_deployments d
            ON d.provider_id=p.id AND d.api_key_id=501 GROUP BY p.id,p.wanted HAVING count(d.model_id)<>p.wanted
    ) OR (SELECT count(*) FROM allowed_key_model_deployments WHERE api_key_id=501)<>39
    THEN RAISE EXCEPTION 'Expected 39 permitted deployments on 7 fixture providers'; END IF;
END $$;

SELECT setval('models_id_seq',GREATEST((SELECT max(id) FROM models),(SELECT last_value FROM models_id_seq)));
SELECT setval('providers_id_seq',GREATEST((SELECT max(id) FROM providers),(SELECT last_value FROM providers_id_seq)));
SELECT setval('model_provider_id_seq',GREATEST((SELECT max(id) FROM model_provider),(SELECT last_value FROM model_provider_id_seq)));
COMMIT;
ANALYZE log_entry;
ANALYZE usage_tokens;
ANALYZE model_provider;
