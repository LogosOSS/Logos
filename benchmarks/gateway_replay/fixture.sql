\set ON_ERROR_STOP on
BEGIN;
UPDATE providers SET auth_name='Authorization', auth_format='Bearer {}', api_key='bench-upstream-key', base_url='http://127.0.0.1:29100' WHERE id=501 AND name='bench-cloud-upstream';
INSERT INTO models(id,name) VALUES(503,'bench-local-model');
INSERT INTO providers(id,name,provider_type,base_url,privacy_level,auth_name,auth_format) VALUES(503,'bench-local-upstream','logosnode','http://127.0.0.1:29100','LOCAL','','');
INSERT INTO model_provider(id,model_id,provider_id) VALUES(503,503,503);
INSERT INTO team_model_permissions(team_id,model_id) VALUES(501,503);
INSERT INTO team_provider_permissions(team_id,provider_id) VALUES(501,503);
COMMIT;
