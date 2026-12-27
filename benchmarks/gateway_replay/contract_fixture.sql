\set ON_ERROR_STOP on
BEGIN;
-- This provider is a loopback-only synthetic endpoint in the isolated contract namespace.
UPDATE providers SET auth_name='Authorization', auth_format='Bearer {}', api_key='bench-upstream-key',
       base_url='http://127.0.0.1:29100'
WHERE id=501 AND name='bench-cloud-upstream';
INSERT INTO model_aliases(model_id,alias) VALUES (501,'contract-cloud-alias'),(501,'contract-whisper');
INSERT INTO token_prices(type_id, model_id, provider_id, unit, min_context_tokens, service_tier, valid_from, price_per_k_unit)
SELECT id,501,501,'token',0,'default','2020-01-01T00:00:00Z',5000
FROM token_types WHERE name='billed_input_cache_read';

INSERT INTO teams(id,name,privacy_scope) VALUES(651,'contract-local-only','LOCAL');
INSERT INTO team_members(user_id,team_id,is_owner) VALUES(501,651,true);
INSERT INTO api_keys(id,key_value,name,key_type,team_id,user_id,environment,log,settings,default_priority,is_active,use_custom_permissions)
VALUES(651,'lg-contract-local','contract-local','developer',651,501,'test','BILLING','{}',1,true,false),
      (652,'lg-contract-custom','contract-custom','application',651,NULL,'test','FULL','{}',1,true,true);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(651,503),(651,501);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(651,503),(651,501);
INSERT INTO api_key_model_permissions(api_key_id,model_id) VALUES(652,503);
INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES(652,503);

-- Explicit grants on an application key can exceed its team's defaults.
-- The budget stays explicit: the schema default is 0, which admission
-- enforces as "exhausted" and would answer every cloud case with HTTP 402.
INSERT INTO teams(id,name,privacy_scope,default_monthly_budget_micro_cents) VALUES(653,'contract-custom-grants','WORLDWIDE',100000000);
INSERT INTO team_members(user_id,team_id,is_owner) VALUES(501,653,true);
INSERT INTO api_keys(id,key_value,name,key_type,team_id,user_id,environment,log,settings,default_priority,is_active,use_custom_permissions)
VALUES(653,'lg-contract-granted','granted','application',653,NULL,'test','FULL','{}',1,true,true),
      (655,'lg-contract-inherited','inherited','developer',653,501,'test','BILLING','{}',1,true,false);
INSERT INTO api_key_model_permissions(api_key_id,model_id) VALUES(653,501);
INSERT INTO api_key_provider_permissions(api_key_id,provider_id) VALUES(653,501);

INSERT INTO models(id,name) VALUES(654,'contract-capped-model');
INSERT INTO providers(id,name,provider_type,cloud_provider_type,base_url,privacy_level,auth_name,auth_format,api_key)
VALUES(654,'contract-capped-provider','cloud','openai','http://127.0.0.1:29100','CLOUD_IN_EU_BY_US_PROVIDER',
       'Authorization','Bearer {}','bench-upstream-key');
INSERT INTO model_provider(id,model_id,provider_id) VALUES(654,654,654);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,654);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,654);
INSERT INTO provider_spend_policies(provider_id,effective_month,limit_micro_cents)
VALUES(654,date_trunc('month',current_timestamp AT TIME ZONE 'UTC')::date,0);
INSERT INTO models(id,name) VALUES(656,'contract-azure-chat'),(657,'contract-image'),(658,'contract-native-messages');
INSERT INTO providers(id,name,provider_type,cloud_provider_type,base_url,privacy_level,auth_name,auth_format,api_key)
VALUES(656,'contract-azure','cloud','azure','http://127.0.0.1:29100','CLOUD_IN_EU_BY_US_PROVIDER',
       'api-key','{}','synthetic-provider-wide'),
      (658,'contract-anthropic','cloud','anthropic','http://127.0.0.1:29100','CLOUD_IN_EU_BY_US_PROVIDER',
       'x-api-key','{}','synthetic-native');
INSERT INTO model_provider(id,model_id,provider_id,endpoint,api_key) VALUES
 (656,656,656,'http://127.0.0.1:29100/openai/deployments/chat-unit/chat/completions?api-version=old','synthetic-azure-model-key'),
 (657,657,656,'http://127.0.0.1:29100/openai/deployments/image-unit/images/generations',NULL),
 (658,658,658,NULL,NULL);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,656),(501,657),(501,658);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,656),(501,658);
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT type_id,656,656,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit
FROM token_prices WHERE model_id=501 AND provider_id=501;

INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT type_id,658,658,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit
FROM token_prices WHERE model_id=501 AND provider_id=501;

-- The same model is served by one cloud provider and two eligible workers.
INSERT INTO models(id,name) VALUES(659,'contract-mixed-handoff');
INSERT INTO providers(id,name,provider_type,base_url,privacy_level,auth_name,auth_format)
VALUES(660,'contract-second-worker','logosnode','http://127.0.0.1:29100','LOCAL','','');
INSERT INTO model_provider(id,model_id,provider_id) VALUES(659,659,501),(660,659,503),(661,659,660);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,659),(651,659);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,660),(651,660);

UPDATE api_keys SET settings='{"budget_limit_micro_cents":0,"cloud_rpm_limit":1,"cloud_tpm_limit":100000}'::jsonb
WHERE id=502 AND key_value='lg-bench-gw-budget-0000';
INSERT INTO token_types(name,description) VALUES('audio_milliseconds','') ON CONFLICT(name) DO NOTHING;
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT id,501,501,'millisecond',0,'default','2020-01-01T00:00:00Z',2000
FROM token_types WHERE name='audio_milliseconds';
INSERT INTO models(id,name) VALUES(662,'contract-metered-image');
INSERT INTO model_provider(id,model_id,provider_id) VALUES(662,662,501);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,662);
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT id,662,501,CASE name WHEN 'billed_output_pixels' THEN 'pixel' ELSE 'image' END,
       0,'default','2020-01-01T00:00:00Z',CASE name WHEN 'billed_output_pixels' THEN 1000 ELSE 500000 END
FROM token_types WHERE name IN ('billed_output_images','billed_output_pixels');
INSERT INTO models(id,name) VALUES(663,'contract-rerank');
INSERT INTO model_provider(id,model_id,provider_id) VALUES(663,663,501);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,663);
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT id,663,501,'request',0,'default','2020-01-01T00:00:00Z',731000
FROM token_types WHERE name='billed_requests';
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT id,658,658,'token',0,'default','2020-01-01T00:00:00Z',price
FROM (VALUES ('billed_input_cache_write',3000),('billed_input_cache_write_1h',13000)) AS p(name,price)
JOIN token_types USING(name);
INSERT INTO models(id,name) VALUES(664,'contract-native-modalities');
INSERT INTO policies(id,name,api_key_id,threshold_privacy,threshold_cost)
VALUES (664,'contract-native-policy',501,'CLOUD_NOT_IN_EU_BY_US_PROVIDER',-1024);
INSERT INTO model_provider(id,model_id,provider_id) VALUES(664,664,501);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,664);
INSERT INTO token_prices(type_id,model_id,provider_id,unit,min_context_tokens,service_tier,valid_from,price_per_k_unit)
SELECT id,664,501,'token',0,'default','2020-01-01T00:00:00Z',price
FROM (VALUES ('billed_input_uncached',1000),('billed_input_cache_read',2000),('billed_input_audio',3000),
             ('billed_input_audio_cache_read',4000),('billed_input_image_tokens',5000),('billed_output_text',6000),
             ('billed_output_reasoning',7000),('billed_output_audio',8000),('billed_output_image_tokens',9000),
             ('billed_output_video_tokens',10000)) AS p(name,price) JOIN token_types USING(name);
COMMIT;
