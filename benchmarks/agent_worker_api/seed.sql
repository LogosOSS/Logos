CREATE TABLE agent_worker_registry (worker_id text, environment text, installation_id uuid);
INSERT INTO agent_worker_registry VALUES ('worker','test','11111111-2222-4333-8444-555555555555');
CREATE TABLE team_repositories (id bigint PRIMARY KEY, agent_enabled bool, repo_slug text,
    agent_egress_hosts jsonb, agent_egress_unrestricted bool);
INSERT INTO team_repositories VALUES (1, true, 'example/test', '["example.invalid"]', false);
CREATE TABLE agent_sessions (id bigint PRIMARY KEY, worker_id text, status text, egress_token_hash text,
    team_repository_id bigint, repo_slug text);
INSERT INTO agent_sessions VALUES (1,'worker','running',repeat('a',64),1,'example/test');
