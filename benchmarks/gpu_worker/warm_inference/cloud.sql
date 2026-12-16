BEGIN;
INSERT INTO teams(id,name,default_cloud_rpm_limit,default_cloud_tpm_limit,default_monthly_budget_micro_cents,team_monthly_budget_micro_cents)
VALUES(344808,'cloud replay',NULL,NULL,NULL,NULL);
INSERT INTO users(id,username,prename,name,email,role)
VALUES(344808,'cloud-replay','Cloud','Replay','cloud-replay@example.invalid','app_developer');
INSERT INTO team_members(team_id,user_id,is_owner) VALUES(344808,344808,true);
INSERT INTO api_keys(id,key_value,name,team_id,user_id,log)
VALUES(344808,'lg-cloud-replay','cloud replay',344808,344808,'BILLING');
INSERT INTO models(id,name,description) VALUES(344808,'bench-cloud-model','A model for short deterministic replies');
INSERT INTO providers(id,name,base_url,provider_type,cloud_provider_type,privacy_level,auth_name,auth_format,api_key)
VALUES(344808,'bench-cloud-upstream',:'origin','cloud','openai','CLOUD_IN_EU_BY_US_PROVIDER','Authorization','Bearer {}','bench-upstream-key');
INSERT INTO model_provider(provider_id,model_id) VALUES(344808,344808);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(344808,344808);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(344808,344808);
COMMIT;
