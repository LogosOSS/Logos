-- Synthetic provider inside the disposable E2E database.
INSERT INTO providers (id,name,provider_type,base_url,privacy_level,auth_name,auth_format,api_key)
VALUES (344001,'worker-replay','logosnode','http://worker.invalid','LOCAL','','{}','worker-session-replay-key');
