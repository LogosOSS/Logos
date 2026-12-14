CREATE TABLE agent_workspaces (
                id SERIAL PRIMARY KEY, name text UNIQUE, base_branch text, volume_name text,
                created_by text, ephemeral boolean);
CREATE TABLE agent_sessions (
                worker_id TEXT,
                id SERIAL PRIMARY KEY, workspace_id integer REFERENCES agent_workspaces(id),
                task text, status text, created_by text, open_pull_request boolean,
                deploy_to_dev boolean, screenshot_paths jsonb, no_push boolean, trigger_kind text,
                trigger_ref text, priority integer, priority_reason text, repo_url text, repo_slug text,
                error text, pr_url text, verification_command text, team_repository_id integer);
CREATE TABLE team_repositories (
                id SERIAL PRIMARY KEY, team_id integer, repo_url text, repo_slug text, branch text DEFAULT 'main',
                agent_enabled boolean DEFAULT false, automatic_workflow_analysis boolean DEFAULT false);
CREATE TABLE team_repository_credentials (
                id SERIAL PRIMARY KEY, team_repository_id integer, encrypted_private_key text,
                revoked_at timestamptz);
CREATE TABLE api_keys (
                id SERIAL PRIMARY KEY, key_value TEXT UNIQUE, team_id INT, is_active BOOL)
