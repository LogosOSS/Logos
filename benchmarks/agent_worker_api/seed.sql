CREATE TABLE agent_worker_registry (worker_id text, environment text, installation_id uuid,
    singleton boolean PRIMARY KEY DEFAULT true, last_contact timestamptz, ready boolean, resources jsonb);
INSERT INTO agent_worker_registry (worker_id,environment,installation_id) VALUES ('worker','test','11111111-2222-4333-8444-555555555555');
CREATE TABLE team_repositories (id bigint PRIMARY KEY, agent_enabled bool, repo_slug text,
    agent_egress_hosts jsonb, agent_egress_unrestricted bool);
INSERT INTO team_repositories VALUES (1, true, 'example/test', '["example.invalid"]', false);
CREATE TABLE agent_sessions (id bigint PRIMARY KEY, worker_id text, status text, egress_token_hash text,
    team_repository_id bigint, repo_slug text);
INSERT INTO agent_sessions VALUES (1,'worker','running',repeat('a',64),1,'example/test');


-- Python loads the session projection, including workspace and team metadata,
-- before returning its event log. Both arms read the same rows.
CREATE TABLE users(keycloak_id uuid PRIMARY KEY,role text,is_active boolean);
INSERT INTO users VALUES ('25d630b4-32ba-4668-93fd-d14b1c9a76b5','logos_admin',true);
CREATE TABLE teams(id bigint PRIMARY KEY,name text);
CREATE TABLE agent_workspaces(id bigint PRIMARY KEY,name text);
INSERT INTO agent_workspaces VALUES (1,'test workspace');
ALTER TABLE team_repositories ADD COLUMN team_id bigint;
ALTER TABLE agent_sessions ADD COLUMN workspace_id bigint DEFAULT 1,
    ADD COLUMN task text, ADD COLUMN model text, ADD COLUMN inference_provider_id bigint,
    ADD COLUMN inference_model_id bigint, ADD COLUMN inference_base_url text, ADD COLUMN branch_name text,
    ADD COLUMN pr_url text, ADD COLUMN created_by text, ADD COLUMN created_at timestamptz,
    ADD COLUMN started_at timestamptz, ADD COLUMN finished_at timestamptz, ADD COLUMN exit_code int,
    ADD COLUMN error text, ADD COLUMN container_id text, ADD COLUMN open_pull_request boolean,
    ADD COLUMN deploy_to_dev boolean, ADD COLUMN screenshot_paths jsonb, ADD COLUMN no_push boolean,
    ADD COLUMN trigger_kind text, ADD COLUMN trigger_ref text, ADD COLUMN trigger_title text, ADD COLUMN reply_target text, ADD COLUMN reaction_target text,
    ADD COLUMN priority int, ADD COLUMN priority_reason text, ADD COLUMN environment_notes text, ADD COLUMN repo_url text,
    ADD COLUMN verification_command text, ADD COLUMN repo_base_branch text, ADD COLUMN push_repo_slug text,
    ADD COLUMN memory_mb bigint, ADD COLUMN memory_override_mb bigint, ADD COLUMN memory_peak_bytes bigint,
    ADD COLUMN subagent_count int, ADD COLUMN progress_percent int, ADD COLUMN progress_active_s int,
    ADD COLUMN progress_reported_at timestamptz, ADD COLUMN active_seconds int, ADD COLUMN active_since timestamptz,
    ADD COLUMN tokens_in bigint, ADD COLUMN tokens_out bigint, ADD COLUMN cost_usd numeric;
CREATE TABLE agent_events(id bigint PRIMARY KEY,session_id bigint,ts timestamptz,kind text,payload jsonb);
INSERT INTO agent_events SELECT id,1,'2026-01-01'::timestamptz,'log',jsonb_build_object('line','fixture '||id)
    FROM generate_series(1,16) AS id;

UPDATE agent_sessions SET task='fixture',created_by='operator',created_at='2026-01-01',priority=50,active_seconds=0;
UPDATE agent_worker_registry SET last_contact=now(),ready=true,
    resources='{"max_parallel":4,"session_memory_mb":512,"budget_mb":4096,"memory":{}}';
ALTER TABLE agent_sessions ADD COLUMN reply_attempts int NOT NULL DEFAULT 0, ADD COLUMN reply_posted_at timestamptz;
CREATE TABLE agent_worker_receipts(worker_id text,request_id uuid,request_digest text,result jsonb,
    created_at timestamptz DEFAULT now(),PRIMARY KEY(worker_id,request_id));

CREATE TABLE agent_controls(id int PRIMARY KEY,mode text,mode_reason text,max_parallel int,session_memory_mb int,
    comments_scanned_at timestamptz, updated_by text, updated_at timestamptz);
INSERT INTO agent_controls(id,mode) VALUES(1,'running');
CREATE TABLE api_keys(id bigint PRIMARY KEY, internal_service text,is_active boolean);
INSERT INTO api_keys VALUES(42,'agent',true);
CREATE TABLE models(id bigint PRIMARY KEY,name text);
CREATE TABLE providers(id bigint PRIMARY KEY,provider_type text,reserved boolean);
CREATE TABLE model_provider(model_id bigint,provider_id bigint);
CREATE TABLE model_aliases(model_id bigint,alias text);
INSERT INTO models VALUES(7,'local-model');
INSERT INTO providers VALUES(1,'logosnode',false);
INSERT INTO model_provider VALUES(7,1);
